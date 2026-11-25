package run_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const runbookPath = "../../../docs/recovery/runbook-serverless-onboarding.md"

type shBlock struct {
	line int // 1-based line of the opening fence
	text string
}

// bashBlocks returns the fenced ```bash blocks of the runbook, with the fence's
// list indentation removed (what a reader copies from the rendered Markdown).
func bashBlocks(t *testing.T) []shBlock {
	t.Helper()
	raw, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatal(err)
	}
	var (
		blocks []shBlock
		cur    *shBlock
		indent string
		body   []string
	)
	for i, l := range strings.Split(string(raw), "\n") {
		trim := strings.TrimLeft(l, " ")
		switch {
		case cur == nil && trim == "```bash":
			indent = l[:len(l)-len(trim)]
			cur = &shBlock{line: i + 1}
			body = nil
		case cur != nil && trim == "```":
			cur.text = strings.Join(body, "\n")
			blocks = append(blocks, *cur)
			cur = nil
		case cur != nil:
			body = append(body, strings.TrimPrefix(l, indent))
		}
	}
	if cur != nil {
		t.Fatalf("unterminated bash block at line %d", cur.line)
	}
	if len(blocks) == 0 {
		t.Fatal("no bash blocks found in the runbook")
	}
	return blocks
}

var heredocRe = regexp.MustCompile(`<<-?\s*'?"?[A-Z_]+'?"?\s*$`)

// In a script fed to bash through a heredoc, bash reads the script from stdin, so
// a plain `read` consumes the NEXT LINE OF THE SCRIPT instead of the keyboard and
// silently skips the confirmation. Every such read must use </dev/tty.
func TestRunbookHeredocReadsFromTTY(t *testing.T) {
	t.Parallel()
	for _, b := range bashBlocks(t) {
		hasHeredoc := false
		for _, l := range strings.Split(b.text, "\n") {
			if heredocRe.MatchString(strings.TrimSpace(l)) {
				hasHeredoc = true
			}
		}
		if !hasHeredoc {
			continue
		}
		for _, l := range strings.Split(b.text, "\n") {
			s := strings.TrimSpace(l)
			// `x | while read -r y` and `done < file` take their data elsewhere.
			if !strings.HasPrefix(s, "read ") {
				continue
			}
			if !strings.Contains(s, "</dev/tty") {
				t.Errorf("block at line %d: %q reads from the script's own stdin; add </dev/tty", b.line, s)
			}
		}
	}
}

// A mutating command must only appear inside a strict `bash -euo pipefail` block.
func TestRunbookMutatingCommandsAreGuarded(t *testing.T) {
	t.Parallel()
	for _, b := range bashBlocks(t) {
		for _, cmd := range []string{"aws cloudformation delete-stack", "aws lambda delete-event-source-mapping"} {
			if strings.Contains(b.text, cmd) && !strings.Contains(b.text, "bash -euo pipefail") {
				t.Errorf("block at line %d runs %q outside a `bash -euo pipefail` block", b.line, cmd)
			}
		}
	}
}
