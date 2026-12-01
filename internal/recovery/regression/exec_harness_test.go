//go:build regression

package regression

// EXEC-SEAM (DEV-893): the same REG-1 scenarios, driven through
// actions/deploy.ExecWith instead of deployer.Deploy.
//
// This file is NOT copied by regen-golden.sh into the origin/main worktree (main
// has no ExecWith): the golden stays the one main produced with the deployer-level
// harness, and these tests compare the Exec level against it.
//
// What the fakes stand for (everything else in Exec is the real production code):
//
//	LoadAWSConfig     the aws.Config of the in-process AWS endpoint (HTTPClient that
//	                  records every call and serves Lambda from the B1 fake). The real
//	                  one loads credentials from the machine. Every client Exec builds
//	                  (Lambda, SSM, IAM, HTTP API) derives from this config.
//	GetAccountID      the fixed account 123456789012. The real one calls STS.
//	LoadServiceConfig a *config.ServiceConfig built from the scenario's DeployParams
//	                  (see execInputsFor). The real one runs `pkl` on service.pkl.
//	BuildAppConfig    a no-op that marks the end of the Exec preflight phase (it is
//	                  the first dependency Exec calls after the role check). The real
//	                  one runs `pkl` on app.pkl.
//	NewBuilder        a packager that writes the scenario's zip bytes into a fresh
//	                  temp dir, like the real one writes the zip of `go build`.
//
// What Exec adds on top of Deploy, and how it is compared:
//   - Before Deploy, Exec observes the role of every function (GetFunction,
//     GetAlias, GetFunction(version)). The golden of a plain scenario has none of
//     that, so the calls recorded before BuildAppConfig are checked to be an
//     ObserveRole sequence and the calls after it must equal the golden exactly.
//     Scenarios that already include the preflight in the golden (role-*) are
//     compared whole.
//   - Exec does not return the DeployResult. What it shows is logged: the summary
//     line carries the version and "(created)", and a failure is logged as
//     "deploy: <error>". Those are captured and compared with the golden's Result
//     and Error; PrunedCount, Strategy and BlueVersion show up in the call sequence.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
)

const execAccount = "123456789012"

// execRoleOverride: scenarios whose role check wants a role other than testRole
// (the golden only keeps it inside the preflight closure).
var execRoleOverride = map[string]string{
	"role-change-is-blocked-before-deploy": "arn:aws:iam::123456789012:role/other",
}

// execInputs is what Exec is fed for one scenario.
type execInputs struct {
	svc  *config.ServiceConfig
	opts deployaction.Options
	// carrier: the function got a no-op event of an unknown type so that Exec
	// derives healthEnabled=false (see execInputsFor).
	carrier bool
	// engineMarker: the handler source imports the framev2 engine so that Exec
	// derives healthEnabled=true for a function with non-SQS events.
	engineMarker bool
}

// carrierCall is the only AWS call a carrier event adds: the deployer syncs the
// event sources, finds one of an unknown type to skip, and lists the mappings it
// may have to remove. Nothing else changes: the list is empty.
var carrierCall = Call{Service: "lambda", Operation: "ListEventSourceMappings", Params: map[string]any{"FunctionName": fnName + ":live"}}

// execGolden maps a scenario to the golden Exec must match when it is not the
// scenario's own: Exec runs the role preflight before Deploy and that preflight
// already refuses a split alias (with its own message), so the deployer's refusal
// is never reached through Exec.
var execGolden = map[string]string{
	"split-alias-blocks-deploy": "role-preflight-blocks-split-alias",
}

// execInputsFor turns the final DeployParams of a scenario into what Exec has to
// be given for it to build those same params. ok=false carries the reason why the
// scenario cannot be expressed through Exec's inputs.
func execInputsFor(name string, p deployer.DeployParams, serviceDir string) (in execInputs, why string) {
	if p.ForceResolveTo != "" {
		return in, "Exec never sets ForceResolveTo (only the resolve command does)"
	}
	for _, ev := range p.Events {
		if _, ok := ev["http"]; ok {
			return in, "an http event makes Exec compile and reconcile an HTTP API (API Gateway fakes are not modelled)"
		}
		if _, ok := ev["httpApi"]; ok {
			return in, "an httpApi event makes Exec compile and reconcile an HTTP API (API Gateway fakes are not modelled)"
		}
	}
	if p.HealthPayload != nil || p.HealthResponseRequired {
		return in, "the health payload/status requirement only comes from http events or a framev2 handler"
	}
	// Exec derives healthEnabled from the events and the handler's imports: true
	// without events or with only SQS, otherwise only with a framev2/decorator import.
	derived := !hasNonSQSEvent(p.Events)
	events := p.Events
	switch {
	case p.HealthEnabled && !derived:
		in.engineMarker = true // the handler imports the framev2 engine
	case !p.HealthEnabled && derived:
		in.carrier = true // add an event of an unknown type, which only costs one list call
		events = append(append([]map[string]any{}, p.Events...), map[string]any{"carrier": map[string]any{}})
	}
	pol := p.RolloutPolicy
	if pol.Bake > 0 {
		return in, "a bake window needs bake >= metrics delay + evaluation window in whole seconds: the test would wait that long for real"
	}

	role := p.Role
	if r, ok := execRoleOverride[name]; ok {
		role = r
	}
	in.svc = &config.ServiceConfig{
		Stage: p.Stage, Region: "us-east-1", Name: "svc", Role: role,
		Runtime: p.Runtime, Architecture: p.Architecture, Timeout: p.Timeout, MemorySize: p.MemorySize,
		Environment: p.Environment, Layers: p.Layers, VPC: p.VPC, Tags: p.Tags,
		LogRetention: p.LogRetentionDays, Alias: p.Alias,
		Functions: map[string]config.FunctionConfig{"handler": {
			Concurrency: p.Concurrency, ProvisionedConcurrency: p.ProvisionedConcurrency,
			Destinations: p.Destinations, Events: events,
			AllowUnsafeDeploy: !p.HealthEnabled, // gradual without a healthcheck is refused otherwise
		}},
	}
	in.opts = deployaction.Options{ServiceDir: serviceDir, Stage: p.Stage, KeepVersions: p.KeepVersions}
	if p.RolloutStrategy != deployer.RolloutStrategyGradual { // gradual is Exec's default: leave it unset
		in.opts.Rollout = string(p.RolloutStrategy)
	}

	// Policy. If the scenario runs the shipped defaults (only the sleeps shortened),
	// Exec must produce them itself: steps, evaluation window, error-rate threshold
	// and minimum invocations are NOT overridden. The three durations that are
	// waited on or validated against each other (interval, bake, metrics delay) are
	// set to 1s/0/0 because Exec refuses an interval that is not above the metrics
	// delay and the real values are minutes; they do not show on the wire.
	def := deployer.DefaultRolloutConfig()
	def.Interval, def.Bake, def.MetricsDelay = pol.Interval, pol.Bake, pol.MetricsDelay
	in.opts.StepSecondsSet, in.opts.StepSeconds = true, 1
	in.opts.BakeSecondsSet, in.opts.BakeSeconds = true, 0
	in.opts.MetricsDelaySecondsSet, in.opts.MetricsDelaySeconds = true, 0
	if reflect.DeepEqual(def, *pol) {
		return in, ""
	}
	if pol.MetricsDelay != 0 {
		return in, "a non-zero metrics delay is not expressible in whole seconds below the step interval"
	}
	if pol.EvaluationWindow%time.Second != 0 {
		return in, "evaluation window is not a whole number of seconds"
	}
	steps := make([]string, len(pol.Steps))
	for i, s := range pol.Steps {
		steps[i] = fmt.Sprint(s)
	}
	in.opts.RolloutSteps = strings.Join(steps, ",")
	in.opts.ErrorThresholdSet, in.opts.ErrorThreshold = true, pol.ErrorRateThreshold
	in.opts.MinInvocationsSet, in.opts.MinInvocations = true, pol.MinInvocations
	in.opts.EvaluationSecondsSet, in.opts.EvaluationSeconds = true, int(pol.EvaluationWindow/time.Second)
	return in, ""
}

func hasNonSQSEvent(events []map[string]any) bool {
	for _, ev := range events {
		for k := range ev {
			if k != "sqs" {
				return true
			}
		}
	}
	return false
}

// hostRecorder counts the requests per AWS host that reach the endpoint.
type hostRecorder struct {
	next  http.RoundTripper
	mu    sync.Mutex
	hosts map[string]int
}

func (h *hostRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.hosts[req.URL.Host]++
	h.mu.Unlock()
	return h.next.RoundTrip(req)
}

func (h *hostRecorder) seen(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for host, c := range h.hosts {
		if strings.HasPrefix(host, prefix) {
			n += c
		}
	}
	return n
}

// fakePackager stands for `go build` + zip.
type fakePackager struct {
	zip []byte
	rec *execRecorder
}

func (f fakePackager) BuildAndPackage(context.Context) (string, error) {
	f.rec.add("BuildAndPackage")
	dir, err := os.MkdirTemp("", "reg1-exec-zip-*") // its own dir: Exec removes filepath.Dir(zip)
	if err != nil {
		return "", err
	}
	zipPath := filepath.Join(dir, "bootstrap.zip")
	return zipPath, os.WriteFile(zipPath, f.zip, 0o600)
}

// execRecorder records the order and arguments of the dependency calls.
type execRecorder struct {
	mu       sync.Mutex
	order    []string
	boundary int // number of AWS calls made when BuildAppConfig ran
}

func (r *execRecorder) add(s string) {
	r.mu.Lock()
	r.order = append(r.order, s)
	r.mu.Unlock()
}

// execRun is what one scenario produced through ExecWith.
type execRun struct {
	err      error
	calls    []Call
	boundary int
	carrier  bool
	arch     string
	order    []string
	stdout   string
	stderr   string
	hosts    *hostRecorder
}

// newServiceDir makes the directory Exec resolves: service.pkl and cmd/handler/main.go.
func newServiceDir(t *testing.T, engineMarker bool) string {
	t.Helper()
	main := "package main\n\nfunc main() {}\n"
	if engineMarker {
		main = "package main\n\nimport _ \"example.com/lib/projects/framev2/engine\"\n\nfunc main() {}\n"
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cmd", "handler"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{"service.pkl": "", filepath.Join("cmd", "handler", "main.go"): main} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// captureOutput runs fn with os.Stdout/os.Stderr redirected (internal/pkg/log
// writes there) and returns what was written.
func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var outBuf, errBuf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(&outBuf, outR) }()
	go func() { defer wg.Done(); _, _ = io.Copy(&errBuf, errR) }()
	os.Stdout, os.Stderr = outW, errW
	func() {
		defer func() {
			os.Stdout, os.Stderr = oldOut, oldErr
			_ = outW.Close()
			_ = errW.Close()
		}()
		fn()
	}()
	wg.Wait()
	return outBuf.String(), errBuf.String()
}

// runExecScenario seeds a fresh fake Lambda exactly like runScenario, then runs
// deployaction.ExecWith with the fake dependencies. in is built from the final
// params; the caller has checked the scenario is reachable.
func runExecScenario(t *testing.T, sc scenario, mutate func(*deployaction.Deps)) (execRun, deployer.DeployParams, string) {
	t.Helper()
	l := newFakeLambda()
	e := newEndpoint(l)
	l.SetProvisionedReadyAfter(0)
	if sc.seed != nil {
		sc.seed(t, l, e)
	}
	p := baseParams()
	if sc.setup != nil {
		sc.setup(&p, e)
	}
	probe, _ := execInputsFor(sc.name, p, "")
	serviceDir := newServiceDir(t, probe.engineMarker)
	in, why := execInputsFor(sc.name, p, serviceDir)
	return runExecWith(t, sc, e, p, in, why, mutate)
}

func runExecWith(t *testing.T, sc scenario, e *awsEndpoint, p deployer.DeployParams, in execInputs, why string, mutate func(*deployaction.Deps)) (execRun, deployer.DeployParams, string) {
	t.Helper()
	if why != "" {
		return execRun{}, p, why
	}
	cfg := e.config()
	hosts := &hostRecorder{next: cfg.HTTPClient.(*http.Client).Transport, hosts: map[string]int{}}
	cfg.HTTPClient = &http.Client{Transport: hosts}

	// The faults a scenario schedules ("the 2nd GetFunction") are counted from the
	// start of Deploy in the golden. Exec makes its role-check calls first, so they
	// are held back until BuildAppConfig, which marks the end of that phase.
	sched := struct {
		before, applied map[string]map[int]bool
		reject          map[string]map[int]error
	}{e.throttleBefore, e.throttleApplied, e.rejectErr}
	if sc.preflight == nil {
		e.throttleBefore, e.throttleApplied, e.rejectErr = map[string]map[int]bool{}, map[string]map[int]bool{}, map[string]map[int]error{}
	}

	rec := &execRecorder{}
	deps := deployaction.DefaultDeps()
	deps.LoadAWSConfig = func(_ context.Context, profile string) (awssdk.Config, error) {
		rec.add("LoadAWSConfig:" + profile)
		return cfg, nil
	}
	deps.GetAccountID = func(_ context.Context, c awssdk.Config) (string, error) {
		rec.add("GetAccountID:" + c.Region)
		return execAccount, nil
	}
	deps.LoadServiceConfig = func(_ context.Context, dir, stage, account, region string) (*config.ServiceConfig, error) {
		rec.add(fmt.Sprintf("LoadServiceConfig:%s:%s:%s", stage, account, region))
		return in.svc, nil
	}
	deps.BuildAppConfig = func(_ context.Context, dir, stage, account string) error {
		rec.add(fmt.Sprintf("BuildAppConfig:%s:%s", stage, account))
		rec.boundary = len(e.recorded())
		if sc.preflight == nil { // a scenario's "n-th call" counts from Deploy, as in the golden
			e.mu.Lock()
			e.opCount = map[string]int{}
			e.throttleBefore, e.throttleApplied, e.rejectErr = sched.before, sched.applied, sched.reject
			e.mu.Unlock()
		}
		return nil
	}
	deps.NewBuilder = func(sourcePath, buildTags, goarch string) deployaction.Packager {
		rec.add(fmt.Sprintf("NewBuilder:%s:%q:%s", filepath.Base(sourcePath), buildTags, goarch))
		return fakePackager{zip: p.ZipFile, rec: rec}
	}
	if mutate != nil {
		mutate(&deps)
		if deps.Recovery != nil && deps.Recovery.Flags.Enabled() {
			// The recoverable mode resolves its own rollout (direct in dev) and refuses the
			// classic harness's sub-minimum gradual waits: these scenarios exercise the hook, not the rollout.
			in.opts.Rollout = "direct"
			in.opts.StepSecondsSet, in.opts.StepSeconds = false, 0
			in.opts.BakeSecondsSet, in.opts.BakeSeconds = false, 0
			in.opts.MetricsDelaySecondsSet, in.opts.MetricsDelaySeconds = false, 0
			in.opts.RolloutSteps, in.opts.EvaluationSeconds, in.opts.EvaluationSecondsSet = "", 0, false
		}
	}

	var run execRun
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	run.stdout, run.stderr = captureOutput(t, func() {
		run.err = deployaction.ExecWith(ctx, in.opts, deps)
	})
	run.calls, run.boundary, run.order, run.hosts, run.carrier = e.recorded(), rec.boundary, rec.order, hosts, in.carrier
	run.arch = p.Architecture
	return run, p, ""
}

func loadGolden(t *testing.T, name string) Golden {
	t.Helper()
	b, err := os.ReadFile(goldenPath(name))
	if err != nil {
		t.Fatalf("missing golden: %v", err)
	}
	var g Golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func marshalCalls(calls []Call) string {
	if calls == nil {
		calls = []Call{}
	}
	b, err := json.MarshalIndent(calls, "", "  ")
	if err != nil {
		panic(err)
	}
	return string(b)
}

var reSummaryOK = regexp.MustCompile(`✔ handler\s+v(\S*)\s`)

// compareExecWithGolden returns the differences between an Exec run and the golden.
func compareExecWithGolden(sc scenario, g Golden, run execRun) []string {
	var diffs []string
	// Order of the dependencies Exec calls (the part that ran).
	fullOrder := []string{"LoadAWSConfig:", "GetAccountID:us-east-1", "LoadServiceConfig:dev:" + execAccount + ":us-east-1", "BuildAppConfig:dev:" + execAccount, "NewBuilder:handler:\"\":" + deployer.GoArch(run.arch), "BuildAndPackage"}
	blocked := strings.HasPrefix(g.Preflight, "incompatible:") || strings.HasPrefix(g.Preflight, "observe error:")
	wantOrder := fullOrder
	if blocked {
		wantOrder = fullOrder[:3]
	}
	if len(run.order) != len(wantOrder) {
		diffs = append(diffs, fmt.Sprintf("dependency calls = %v, want %d calls like %v", run.order, len(wantOrder), wantOrder))
	} else {
		for i, w := range wantOrder {
			if !strings.HasPrefix(run.order[i], w) {
				diffs = append(diffs, fmt.Sprintf("dependency call %d = %q, want prefix %q", i, run.order[i], w))
			}
		}
	}

	// AWS calls.
	got := run.calls
	if run.carrier {
		got = stripCarrierCall(got, run.boundary, &diffs)
	}
	switch {
	case blocked: // preflight is part of the golden and nothing else happens
		if marshalCalls(got) != marshalCalls(g.Calls) {
			diffs = append(diffs, "AWS calls differ from the golden (preflight-only scenario):\n"+firstDiff(marshalCalls(g.Calls), marshalCalls(got)))
		}
	case sc.preflight != nil: // preflight + deploy are both in the golden
		if marshalCalls(got) != marshalCalls(g.Calls) {
			diffs = append(diffs, "AWS calls differ from the golden:\n"+firstDiff(marshalCalls(g.Calls), marshalCalls(got)))
		}
	default:
		if run.boundary > len(got) {
			diffs = append(diffs, "boundary beyond the recorded calls")
			break
		}
		pre, post := got[:run.boundary], got[run.boundary:]
		if marshalCalls(post) != marshalCalls(g.Calls) {
			diffs = append(diffs, "AWS calls after the role check differ from the golden:\n"+firstDiff(marshalCalls(g.Calls), marshalCalls(post)))
		}
		if len(pre) == 0 || pre[0].Operation != "GetFunction" || pre[0].Params["Qualifier"] != nil || pre[0].Params["FunctionName"] != fnName {
			diffs = append(diffs, fmt.Sprintf("calls before BuildAppConfig do not start with ObserveRole's GetFunction: %v", pre))
		}
		for _, c := range pre {
			if c.Service != "lambda" || (c.Operation != "GetFunction" && c.Operation != "GetAlias") {
				diffs = append(diffs, fmt.Sprintf("unexpected call before BuildAppConfig (the role check): %s.%s", c.Service, c.Operation))
			}
		}
	}

	// Result and error, as far as Exec shows them.
	switch {
	case strings.HasPrefix(g.Preflight, "incompatible: "):
		want := strings.TrimPrefix(g.Preflight, "incompatible: ")
		if run.err == nil || run.err.Error() != want {
			diffs = append(diffs, fmt.Sprintf("Exec error = %v, want the role incompatibility %q", run.err, want))
		}
	case g.Error != "":
		if run.err == nil || run.err.Error() != "1 function(s) failed to deploy" {
			diffs = append(diffs, fmt.Sprintf("Exec error = %v, want \"1 function(s) failed to deploy\"", run.err))
		}
		if !strings.Contains(run.stderr, "✘ handler  deploy: "+g.Error+"\n") {
			diffs = append(diffs, fmt.Sprintf("failure line missing %q in stderr:\n%s", "deploy: "+g.Error, run.stderr))
		}
	default:
		if run.err != nil {
			diffs = append(diffs, fmt.Sprintf("Exec returned %v, want success", run.err))
		}
		m := reSummaryOK.FindStringSubmatch(run.stdout)
		if m == nil {
			diffs = append(diffs, "no success line in stdout:\n"+run.stdout)
		} else if want := fmt.Sprint(g.Result["Version"]); m[1] != want {
			diffs = append(diffs, fmt.Sprintf("version = %q, want %q", m[1], want))
		}
		created := strings.Contains(run.stdout, "(created)")
		if want, _ := g.Result["Created"].(bool); created != want {
			diffs = append(diffs, fmt.Sprintf("created = %t, want %t", created, want))
		}
	}
	return diffs
}

// stripCarrierCall removes the one call a carrier event adds (after the role
// check), and reports if it is not exactly the call the carrier explains.
func stripCarrierCall(calls []Call, from int, diffs *[]string) []Call {
	want := marshalCalls([]Call{carrierCall})
	out := make([]Call, 0, len(calls))
	removed := 0
	for i, c := range calls {
		if i >= from && marshalCalls([]Call{c}) == want {
			removed++
			continue
		}
		out = append(out, c)
	}
	if removed > 1 {
		*diffs = append(*diffs, fmt.Sprintf("%d ListEventSourceMappings calls for the carrier event, want at most 1", removed))
	}
	return out
}
