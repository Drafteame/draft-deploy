package regression

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// TestNoFlagsExecMatchesMain: with no recovery flags, actions/deploy.Exec (run
// through ExecWith with the fake dependencies documented in exec_harness_test.go)
// makes the same ordered AWS calls as main and reports the same outcome, for every
// REG-1 scenario Exec can be fed. The scenarios it cannot be fed are pinned in
// unreachableThroughExec with the reason.
func TestNoFlagsExecMatchesMain(t *testing.T) {
	var skipped []string
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			run, _, why := runExecScenario(t, sc, nil)
			if why != "" {
				skipped = append(skipped, sc.name+": "+why)
				t.Skip(why)
			}
			for _, d := range compareExecWithGolden(sc, loadGolden(t, goldenFor(sc.name)), run) {
				t.Error(d)
			}
		})
	}
	sort.Strings(skipped)
	t.Logf("%d of %d scenarios are not reachable through Exec:\n%s", len(skipped), len(scenarios), strings.Join(skipped, "\n"))
}

func goldenFor(name string) string {
	if g, ok := execGolden[name]; ok {
		return g
	}
	return name
}

// wantUnreachable pins the scenarios Exec cannot be fed (and why), so a scenario
// cannot silently drop out of the Exec-level check and a newly reachable one is
// noticed.
var wantUnreachable = map[string]string{
	"force-resolve-split-alias-then-deploys":       "ForceResolveTo",
	"gradual-with-traffic-bake-and-metrics-passes": "bake window",
	"http-healthcheck-bad-status-rolls-back":       "http events",
	"http-healthcheck-payload-and-status-required": "http events",
}

func TestExecUnreachableScenariosArePinned(t *testing.T) {
	got := map[string]bool{}
	for _, sc := range scenarios {
		p := baseParams()
		if sc.setup != nil {
			sc.setup(&p, newEndpoint(fakes.NewLambda(func() time.Time { return fixedNow })))
		}
		if _, why := execInputsFor(sc.name, p, ""); why != "" {
			got[sc.name] = true
			if _, ok := wantUnreachable[sc.name]; !ok {
				t.Errorf("scenario %q is not reachable through Exec (%s) and is not pinned", sc.name, why)
			}
		}
	}
	for name := range wantUnreachable {
		if !got[name] {
			t.Errorf("scenario %q is pinned as unreachable but Exec can be fed it now: drop it from wantUnreachable", name)
		}
	}
}

// TestExecCoversEveryGoldenScenario: every golden file belongs to a scenario that
// is either compared through Exec or pinned as unreachable.
func TestExecCoversEveryGoldenScenario(t *testing.T) {
	reached := 0
	for _, sc := range scenarios {
		if _, ok := wantUnreachable[sc.name]; !ok {
			reached++
		}
	}
	if reached+len(wantUnreachable) != len(scenarios) || reached < 40 {
		t.Fatalf("reached=%d unreachable=%d scenarios=%d", reached, len(wantUnreachable), len(scenarios))
	}
}

// TestNoFlagsExecCreatesNoRecoveryClients: Exec with empty flags (today Options has
// none, and the recovery wiring of G1 will add them) builds no DynamoDB or S3 client:
// the AWS config every client of Exec derives from sees no request to either
// service, across a new function, an existing one and one with events, and
// actions/deploy does not depend on the SDK packages that would create them.
//
// G1-B: when Exec gains the opt-in, the client factory it receives has to be
// counted here (0 calls with empty flags) and the dependency assertion below
// replaced by that counter, since the opt-in path legitimately links those packages.
func TestNoFlagsExecCreatesNoRecoveryClients(t *testing.T) {
	for _, name := range []string{"new-function-creates-alias", "existing-function-code-config-alias-gradual", "events-sync-all-types-updates-and-removes-stale", "existing-function-provisioned-concurrency"} {
		t.Run(name, func(t *testing.T) {
			var sc scenario
			for _, s := range scenarios {
				if s.name == name {
					sc = s
				}
			}
			run, _, why := runExecScenario(t, sc, nil)
			if why != "" {
				t.Fatalf("scenario not reachable: %s", why)
			}
			if run.err != nil {
				t.Fatalf("Exec: %v", run.err)
			}
			if n := run.hosts.seen("lambda."); n == 0 {
				t.Fatal("no Lambda request reached the endpoint: the check would pass vacuously")
			}
			for _, svc := range []string{"dynamodb.", "s3.", "s3-"} {
				if n := run.hosts.seen(svc); n != 0 {
					t.Errorf("%d request(s) to %s*: a recovery client was created and used", n, svc)
				}
			}
		})
	}
	for _, tags := range []string{"", "faultinject"} {
		deps := goList(t, tags, "{{.ImportPath}}", "-deps", module+"/internal/actions/deploy")
		for _, d := range deps {
			if isRecovery(d) || strings.HasPrefix(d, "github.com/aws/aws-sdk-go-v2/service/dynamodb") || strings.HasPrefix(d, "github.com/aws/aws-sdk-go-v2/service/s3") {
				t.Errorf("tags=%q: actions/deploy depends on %s", tags, d)
			}
		}
	}
}

// TestExecPublicSignatureIsUnchanged: Exec keeps the signature cmd/ calls.
func TestExecPublicSignatureIsUnchanged(t *testing.T) {
	var _ func(context.Context, deployaction.Options) error = deployaction.Exec
	want := reflect.TypeOf(func(context.Context, deployaction.Options) error { return nil })
	if got := reflect.TypeOf(deployaction.Exec); got != want {
		t.Fatalf("Exec has type %v, want %v", got, want)
	}
}
