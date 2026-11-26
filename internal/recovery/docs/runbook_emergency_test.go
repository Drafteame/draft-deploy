// Package docs_test keeps the emergency runbook honest: the commands it tells a
// person to type must exist in the real cobra tree.
package docs_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands"
	"github.com/Drafteame/draft-deploy/cmd/commands/deploy"
)

const runbook = "../../../docs/recovery/runbook-emergency.md"

var fence = regexp.MustCompile("(?s)```(?:bash|sh)\\n(.*?)```")

// shellCommands returns the commands of the bash blocks of the runbook, with
// line continuations joined and comments dropped.
func shellCommands(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(runbook))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range fence.FindAllStringSubmatch(string(b), -1) {
		joined := strings.ReplaceAll(m[1], "\\\n", " ")
		for line := range strings.SplitSeq(joined, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "export ") {
				continue
			}
			out = append(out, line)
		}
	}
	return out
}

// words splits a command line like a shell would for quotes (no expansion).
func words(line string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	started := false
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
		case r == ' ' || r == '\t':
			if started || cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			_, _ = cur.WriteRune(r)
		}
	}
	if started || cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

var shellVar = regexp.MustCompile(`\$\{?[A-Za-z_][A-Za-z0-9_]*\}?`)

func root() *cobra.Command {
	r := commands.GetCmd()
	// main.go adds these two; the other subcommands come with the root.
	if c, _, _ := r.Find([]string{"deploy"}); c == nil || c.Name() != "deploy" {
		r.AddCommand(deploy.GetCmd())
	}
	return r
}

// Every `draft-deploy ...` line must name a real subcommand, parse with real
// flags, and satisfy its required flags and flag groups.
func TestRunbookDraftDeployCommandsExistInTheCobraTree(t *testing.T) {
	r := root()
	seen := map[string]bool{}
	for _, line := range shellCommands(t) {
		if !strings.HasPrefix(line, "draft-deploy ") {
			continue
		}
		args := words(line)[1:]
		for i, a := range args {
			args[i] = shellVar.ReplaceAllString(a, "x")
		}
		c, rest, err := r.Find(args)
		if err != nil || c == r {
			t.Errorf("%q: no such subcommand (%v)", line, err)
			continue
		}
		if err := c.ParseFlags(rest); err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		if err := c.ValidateRequiredFlags(); err != nil {
			t.Errorf("%q: %v", line, err)
		}
		if err := c.ValidateFlagGroups(); err != nil {
			t.Errorf("%q: %v", line, err)
		}
		seen[c.Name()] = true
		if c.Name() == "adopt" || (c.Name() == "deploy" && slices.Contains(args, "--adopt-drift")) {
			if !slices.Contains(args, "--reason") {
				t.Errorf("%q: adoption without --reason", line)
			}
		}
	}
	for _, want := range []string{"status", "adopt", "deploy"} {
		if !seen[want] {
			t.Errorf("the runbook no longer shows `draft-deploy %s`", want)
		}
	}
}

// The aws commands are a closed list: reads, the alias move and the orphan
// baseline deletion. Anything else is a new mutation that needs a review.
func TestRunbookAWSCommandsAreTheExpectedOnes(t *testing.T) {
	allowed := map[string]bool{
		"sts get-caller-identity": true, "lambda get-alias": true, "lambda list-versions-by-function": true,
		"lambda get-function-configuration": true, "lambda update-alias": true,
		"s3api list-object-versions": true, "s3api delete-object": true,
	}
	var found []string
	for _, line := range shellCommands(t) {
		if !strings.HasPrefix(line, "aws ") {
			continue
		}
		w := words(line)
		key := w[1] + " " + w[2]
		if !allowed[key] {
			t.Errorf("unexpected aws command %q", line)
		}
		if !slices.Contains(w, "--region") {
			t.Errorf("%q has no --region", line)
		}
		found = append(found, key)
	}
	for _, want := range []string{"lambda update-alias", "lambda get-alias", "lambda list-versions-by-function"} {
		if !slices.Contains(found, want) {
			t.Errorf("the runbook no longer shows `aws %s`", want)
		}
	}
}

// update-alias must leave one version with weight 1 and be fenced by RevisionId,
// and no command may print the environment of a function.
func TestRunbookAliasMoveAndNoEnvironmentLeak(t *testing.T) {
	b, err := os.ReadFile(filepath.FromSlash(runbook))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, must := range []string{`--routing-config '{"AdditionalVersionWeights":{}}'`, "--revision-id", "--function-version"} {
		if !strings.Contains(doc, must) {
			t.Errorf("the alias move lost %s", must)
		}
	}
	for _, line := range shellCommands(t) {
		if strings.HasPrefix(line, "aws lambda get-function") && !strings.Contains(line, "--query") {
			t.Errorf("%q prints the whole configuration (environment values)", line)
		}
	}
}
