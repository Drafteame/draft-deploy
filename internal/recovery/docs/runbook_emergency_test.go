// Package docs_test keeps the emergency runbook honest: the commands it tells a
// person to type must exist in the real cobra tree, with the flags they need, and
// the aws commands must be the expected ones. checkDoc is exercised both on the
// real runbook (no problems) and on mutated copies (each one must be caught).
package docs_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/Drafteame/draft-deploy/cmd/commands"
	"github.com/Drafteame/draft-deploy/cmd/commands/deploy"
)

const runbook = "../../../docs/recovery/runbook-emergency.md"

var (
	fence       = regexp.MustCompile("(?s)(?:```|~~~)([A-Za-z]*)\\n(.*?)(?:```|~~~)")
	baselineKey = regexp.MustCompile(`^baselines/[^/]+/[^/]+/(<N\+1>|[0-9]+)\.json$`)
	shellVar    = regexp.MustCompile(`\$\{?[A-Za-z_][A-Za-z0-9_]*\}?`)
	quoted      = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	embedded    = regexp.MustCompile("(?:^|[\\s(`;|&=])(aws|draft-deploy)\\s")
)

// awsFlags is the closed list of aws commands and the flags each may carry.
var awsFlags = map[string][]string{
	"sts get-caller-identity":           {"region", "query", "output"},
	"lambda get-alias":                  {"region", "function-name", "name", "query", "output"},
	"lambda list-versions-by-function":  {"region", "function-name", "query", "output"},
	"lambda get-function-configuration": {"region", "function-name", "qualifier", "query", "output"},
	"lambda update-alias":               {"region", "function-name", "name", "function-version", "routing-config", "revision-id"},
	"s3api list-object-versions":        {"region", "bucket", "prefix", "query", "output"},
	"s3api delete-object":               {"region", "bucket", "key", "version-id"},
}

// awsRequired are the flags a command must carry (checked on the joined line).
var awsRequired = map[string][]string{
	"sts get-caller-identity":           {"region"},
	"lambda get-alias":                  {"region", "function-name", "name"},
	"lambda list-versions-by-function":  {"region", "function-name"},
	"lambda get-function-configuration": {"region", "function-name", "query"},
	"lambda update-alias":               {"region", "function-name", "name", "function-version", "routing-config", "revision-id"},
	"s3api list-object-versions":        {"region", "bucket", "prefix"},
	"s3api delete-object":               {"region", "bucket", "key"},
}

// ddRequired are the flags the runbook must show for each draft-deploy command,
// beyond what cobra itself requires.
var ddRequired = map[string][]string{
	"status": {"service-name", "stage", "region", "state-table", "package-bucket"},
	"adopt":  {"service-name", "stage", "alias", "region", "state-table", "package-bucket", "reason"},
	"deploy": {"service-name", "stage", "state-table", "package-bucket", "request-id"},
	"revert": {"service-name", "stage", "state-table", "package-bucket"},
}

// words splits a command line like a shell would for quotes (no expansion) and
// stops at an unquoted comment.
func words(line string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	started := false
	flush := func() {
		if started || cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
			started = false
		}
	}
loop:
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				_, _ = cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, started = r, true
		case r == '#' && cur.Len() == 0 && !started:
			break loop
		case r == ' ' || r == '\t':
			flush()
		default:
			_, _ = cur.WriteRune(r)
		}
	}
	flush()
	return out
}

func flagName(w string) (string, bool) {
	if !strings.HasPrefix(w, "--") {
		return "", false
	}
	n, _, _ := strings.Cut(strings.TrimPrefix(w, "--"), "=")
	return n, true
}

func root() *cobra.Command {
	r := commands.GetCmd()
	// main.go adds deploy; the other subcommands come with the root.
	if c, _, _ := r.Find([]string{"deploy"}); c == nil || c.Name() != "deploy" {
		r.AddCommand(deploy.GetCmd())
	}
	return r
}

// checkDoc returns every problem it finds in the runbook text.
func checkDoc(doc string) []string {
	var probs []string
	bad := func(f string, a ...any) { probs = append(probs, fmt.Sprintf(f, a...)) }
	r := root()
	seenDD, seenAWS := map[string]bool{}, map[string]bool{}

	for _, m := range fence.FindAllStringSubmatch(doc, -1) {
		lang, body := strings.ToLower(m[1]), m[2]
		switch lang {
		case "bash", "sh":
		case "text", "json": // sample output or data: never a command to type
			for line := range strings.SplitSeq(body, "\n") {
				if t := strings.TrimSpace(line); strings.HasPrefix(t, "aws ") || strings.HasPrefix(t, "draft-deploy ") || strings.HasPrefix(t, "$ ") {
					bad("command in an output fence (%s): %q", lang, t)
				}
			}
			continue
		default:
			bad("fence with language %q: use bash for commands and text or json for output", lang)
			continue
		}
		for line := range strings.SplitSeq(strings.ReplaceAll(body, "\\\n", " "), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			w := words(line)
			// A command hidden behind a prefix, a substitution or an assignment.
			bare := quoted.ReplaceAllString(line, `""`)
			if i := strings.Index(bare, " #"); i >= 0 {
				bare = bare[:i]
			}
			hidden := false
			for _, loc := range embedded.FindAllStringSubmatchIndex(bare, -1) {
				if loc[2] != 0 {
					hidden = true
				}
			}
			if hidden {
				bad("command is not at the start of the line (prefix, assignment, substitution or chain): %q", line)
				continue
			}
			if len(w) == 0 {
				continue
			}
			switch strings.TrimPrefix(w[0], "./") {
			case "aws":
				checkAWS(line, w, seenAWS, bad)
			case "draft-deploy":
				if w[0] != "draft-deploy" {
					bad("draft-deploy must be invoked as `draft-deploy`, not %q", w[0])
				}
				checkDD(r, line, w, seenDD, bad)
			}
		}
	}
	for _, want := range []string{"status", "adopt", "deploy", "revert"} {
		if !seenDD[want] {
			bad("the runbook no longer shows `draft-deploy %s`", want)
		}
	}
	for _, want := range []string{"lambda update-alias", "lambda get-alias", "lambda list-versions-by-function"} {
		if !seenAWS[want] {
			bad("the runbook no longer shows `aws %s`", want)
		}
	}
	return probs
}

func checkAWS(line string, w []string, seen map[string]bool, bad func(string, ...any)) {
	if len(w) < 3 {
		bad("aws command not allowed: %q", line)
		return
	}
	key := w[1] + " " + w[2]
	allowed, ok := awsFlags[key]
	if !ok {
		bad("aws command not allowed: %q", line)
		return
	}
	seen[key] = true
	have := map[string]string{}
	for i := 3; i < len(w); i++ {
		n, isFlag := flagName(w[i])
		if !isFlag {
			continue
		}
		if !slices.Contains(allowed, n) {
			bad("%s: flag --%s is not valid for it: %q", key, n, line)
		}
		val := ""
		if _, v, hasEq := strings.Cut(strings.TrimPrefix(w[i], "--"), "="); hasEq {
			val = v
		} else if i+1 < len(w) {
			val = w[i+1]
		}
		have[n] = val
	}
	for _, n := range awsRequired[key] {
		if _, ok := have[n]; !ok {
			bad("%s: missing --%s in %q", key, n, line)
		}
	}
	if q, ok := have["query"]; ok && strings.Contains(strings.ToLower(q), "environment") {
		bad("%s: --query projects the environment (secrets): %q", key, line)
	}
	if q, ok := have["query"]; ok && slices.Contains([]string{"@", "*", "[*]", "@[*]"}, strings.TrimSpace(q)) {
		bad("%s: --query %q returns the whole configuration (environment values): %q", key, q, line)
	}
	if key == "s3api delete-object" && !baselineKey.MatchString(shellVar.ReplaceAllString(have["key"], "x")) {
		bad("s3api delete-object: --key %q is not baselines/<service>/<stage>/<N+1>.json: %q", have["key"], line)
	}
	if key == "lambda update-alias" && strings.Contains(strings.ToUpper(have["function-version"]), "LATEST") {
		bad("update-alias must not point the alias at $LATEST: %q", line)
	}
}

func checkDD(r *cobra.Command, line string, w []string, seen map[string]bool, bad func(string, ...any)) {
	args := slices.Clone(w[1:])
	for i, a := range args {
		args[i] = shellVar.ReplaceAllString(a, "x")
	}
	c, rest, err := r.Find(args)
	if err != nil || c == r {
		bad("no such draft-deploy subcommand: %q (%v)", line, err)
		return
	}
	// Each line is parsed on its own: what an earlier line set must not count (mutually exclusive flags).
	c.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Changed {
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
	})
	if err := c.ParseFlags(rest); err != nil {
		bad("%q: %v", line, err)
		return
	}
	if err := c.ValidateRequiredFlags(); err != nil {
		bad("%q: %v", line, err)
	}
	if err := c.ValidateFlagGroups(); err != nil {
		bad("%q: %v", line, err)
	}
	seen[c.Name()] = true
	have := map[string]bool{}
	for _, t := range w[1:] {
		if n, ok := flagName(t); ok {
			have[n] = true
		}
	}
	need := slices.Clone(ddRequired[c.Name()])
	if c.Name() == "deploy" && have["adopt-drift"] {
		need = append(need, "adopt-drift", "reason")
	}
	for _, n := range need {
		if !have[n] {
			bad("draft-deploy %s: the runbook line must show --%s: %q", c.Name(), n, line)
		}
	}
}

func readRunbook(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(runbook))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunbookIsConsistentWithTheCommandTree(t *testing.T) {
	if probs := checkDoc(readRunbook(t)); len(probs) > 0 {
		t.Fatalf("%d problem(s):\n- %s", len(probs), strings.Join(probs, "\n- "))
	}
}

// Each mutation is something a careless edit or a wrong runbook could contain;
// the check must flag every one of them.
func TestRunbookCheckCatchesMutations(t *testing.T) {
	doc := readRunbook(t)
	appendFence := func(lang, body string) string {
		mark := "```"
		if strings.HasPrefix(lang, "~~~") {
			mark, lang = "~~~", strings.TrimPrefix(lang, "~~~")
		}
		return doc + "\n" + mark + lang + "\n" + body + "\n" + mark + "\n"
	}
	const get = `aws lambda get-alias --region r --function-name f --name live`
	type mutation struct{ doc, want string }
	cases := map[string]mutation{
		"invented draft-deploy flag":  {strings.ReplaceAll(doc, "--adopt-drift", "--adopt-drifts"), "unknown flag"},
		"invented subcommand":         {strings.ReplaceAll(doc, "draft-deploy adopt --service-name", "draft-deploy adpt --service-name"), "no such draft-deploy subcommand"},
		"adopt without reason":        {strings.Replace(doc, `--reason "alias moved by hand to v$GOOD_VERSION after <incident>, see <ticket>"`, `--profile x`, 1), "--reason"},
		"status without service-name": {appendFence("bash", `draft-deploy status --stage dev --region r --state-table t --package-bucket b`), "must show --service-name"},
		"revert without state-table":  {appendFence("bash", `draft-deploy revert --service-name s --stage dev --package-bucket b`), "must show --state-table"},
		"revert with two targets":     {appendFence("bash", `draft-deploy revert --service-name s --stage dev --state-table t --package-bucket b --to-generation 2 --to-sha abc`), "none of the others can be"},
		"status without region":       {appendFence("bash", `draft-deploy status --service-name s --stage dev --state-table t --package-bucket b`), "must show --region"},
		"invented aws flag":           {appendFence("bash", get+` --nope x`), "flag --nope is not valid"},
		"update-alias lost revision":  {strings.Replace(doc, `--revision-id "$ALIAS_REVISION_ID"`, `--revison-id "$ALIAS_REVISION_ID"`, 1), "flag --revison-id is not valid"},
		"update-alias lost routing":   {strings.Replace(doc, `--routing-config '{"AdditionalVersionWeights":{}}' \`, `\`, 1), "missing --routing-config"},
		"update-alias to $LATEST":     {strings.Replace(doc, `--function-version "$GOOD_VERSION"`, `--function-version '$LATEST'`, 1), "$LATEST"},
		"aws in a console fence":      {appendFence("console", get), `fence with language "console"`},
		"command in a text fence":     {appendFence("text", get), "command in an output fence"},
		"assignment prefix":           {appendFence("bash", `X=$(`+get+`)`), "not at the start of the line"},
		"export of a substitution":    {appendFence("bash", `export X=$(aws lambda get-function --region r --function-name f)`), "not at the start of the line"},
		"env prefix":                  {appendFence("bash", `AWS_PROFILE=x `+get), "not at the start of the line"},
		"sudo prefix":                 {appendFence("bash", `sudo `+get), "not at the start of the line"},
		"chained second command":      {appendFence("bash", get+` && aws lambda delete-function --region r --function-name f`), "not at the start of the line"},
		"environment in query":        {appendFence("bash", `aws lambda get-function-configuration --region r --function-name f --query 'Environment'`), "projects the environment"},
		"query @":                     {appendFence("bash", `aws lambda get-function-configuration --region r --function-name f --query '@'`), "whole configuration"},
		"query *":                     {appendFence("bash", `aws lambda get-function-configuration --region r --function-name f --query '*'`), "whole configuration"},
		"whole configuration":         {appendFence("bash", `aws lambda get-function-configuration --region r --function-name f`), "missing --query"},
		"unlisted aws command":        {appendFence("bash", `aws lambda delete-function --region r --function-name f`), "aws command not allowed"},
		"short aws line (no panic)":   {appendFence("bash", `aws configure`), "aws command not allowed"},
		"bare aws (no panic)":         {appendFence("bash", `aws`), "aws command not allowed"},
		"aws without region":          {appendFence("bash", `aws lambda get-alias --function-name f --name live`), "missing --region"},
		"delete-object wrong key":     {appendFence("bash", `aws s3api delete-object --region r --bucket b --key "baselines/$SERVICE/$STAGE/3.json.bak/../../x"`), "is not baselines/"},
		"delete-object whole prefix":  {appendFence("bash", `aws s3api delete-object --region r --bucket b --key "baselines/"`), "is not baselines/"},
		"./draft-deploy":              {appendFence("bash", `./draft-deploy adpt --service-name s`), "must be invoked as"},
		"tilde fence":                 {appendFence("~~~bash", `draft-deploy adpt --service-name s`), "no such draft-deploy subcommand"},
		"upper case fence":            {appendFence("BASH", `draft-deploy adpt --service-name s`), "no such draft-deploy subcommand"},
	}
	for name, m := range cases {
		if m.doc == doc {
			t.Errorf("%s: the mutation did not change the document (the runbook text moved: update the case)", name)
			continue
		}
		probs := strings.Join(checkDoc(m.doc), "\n")
		if !strings.Contains(probs, m.want) {
			t.Errorf("%s: want a problem containing %q, got:\n%s", name, m.want, probs)
		}
	}
}

// What the runbook must keep saying.
func TestRunbookKeepsTheCriticalFacts(t *testing.T) {
	doc := readRunbook(t)
	for _, must := range []string{
		`'{"AdditionalVersionWeights":{}}'`, "GITHUB_TRIGGERING_ACTOR", "REAL, COMPLETED", "actions: write", "contract-13",
		"ADOPTED", "stubs", "AWS_REGION",
	} {
		if !strings.Contains(doc, must) {
			t.Errorf("the runbook lost %q", must)
		}
	}
}
