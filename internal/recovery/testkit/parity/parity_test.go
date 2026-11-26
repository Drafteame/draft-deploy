//go:build parity

package parity

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
)

var awsRan bool

func TestMain(m *testing.M) {
	code := m.Run()
	if err := writeReport(awsRan); err != nil {
		fmt.Fprintln(os.Stderr, "parity: cannot write report:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// runOn runs the scenario on one target inside its own subtest, so a Fatal in
// the AWS half does not stop the others, and returns what it observed.
func runOn(t *testing.T, sc Scenario, tgt Target) *Obs {
	obs := &Obs{}
	t.Run(tgt.Name(), func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sc.Run(&Ctx{T: t, Ctx: ctx, Tgt: tgt, Cl: tgt.Client(), Obs: obs})
	})
	return obs
}

func known(sc Scenario, key string) (string, bool) {
	pats := make([]string, 0, len(sc.KnownFake))
	for p := range sc.KnownFake {
		pats = append(pats, p)
	}
	sort.Strings(pats)
	for _, p := range pats {
		if matchKey(p, key) {
			return sc.KnownFake[p], true
		}
	}
	return "", false
}

func get(o *Obs, key string) string {
	if o == nil {
		return "-"
	}
	if v, ok := o.Get(key); ok {
		return v
	}
	return missing
}

// compare builds the report rows and fails on every divergence that is not a
// declared known one.
func compare(t *testing.T, sc Scenario, fake, aws *Obs) {
	keys := []string{}
	seen := map[string]bool{}
	add := func(o *Obs) {
		if o == nil {
			return
		}
		for _, f := range o.Facts {
			if !seen[f.Key] {
				seen[f.Key] = true
				keys = append(keys, f.Key)
			}
		}
	}
	add(fake)
	add(aws)
	for k := range sc.Expect {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		r := Row{Scenario: sc.Name, Assumption: sc.Assumption, Key: k, Fake: get(fake, k), AWS: get(aws, k)}
		e, hasExp := sc.Expect[k]
		if hasExp {
			r.Expected, r.Unsure = e.Val, e.Unsure
		}
		reason, isKnown := known(sc, k)
		switch {
		case aws != nil:
			if r.Fake == r.AWS {
				r.Status = stSame
			} else if isKnown {
				r.Status, r.Note = stKnown, reason
			} else {
				r.Status = stNew
				t.Errorf("%s %s: fake=%q aws=%q (new divergence: fix the fake of B1 or the code that assumed it)", sc.Name, k, r.Fake, r.AWS)
			}
			if hasExp && r.AWS != e.Val {
				r.Note = joinNote(r.Note, fmt.Sprintf("AWS devolvio %q y el esperado documentado era %q: corregir la documentacion", r.AWS, e.Val))
			}
		case sc.FakeOnly != "":
			r.Status, r.Note = stFakeOnly, sc.FakeOnly
			failIfOff(t, sc, k, r, e, hasExp, isKnown)
		default:
			r.Status = stNoAWS
			failIfOff(t, sc, k, r, e, hasExp, isKnown)
		}
		if aws == nil && hasExp && r.Fake != e.Val {
			r.Note = joinNote(r.Note, fmt.Sprintf("fake=%q, esperado=%q", r.Fake, e.Val))
			if isKnown {
				r.Note = joinNote(r.Note, "divergencia conocida: "+reason)
			}
		}
		addRows(r)
	}
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// failIfOff checks the fake against the documented expectation when AWS did not run.
func failIfOff(t *testing.T, sc Scenario, k string, r Row, e Expectation, hasExp, isKnown bool) {
	if !hasExp || r.Fake == e.Val || isKnown {
		return
	}
	if e.Unsure {
		t.Logf("%s %s: fake=%q differs from an unverified expectation %q", sc.Name, k, r.Fake, e.Val)
		return
	}
	t.Errorf("%s %s: fake=%q but Lambda is documented to give %q (declare it in KnownFake or fix the fake)", sc.Name, k, r.Fake, e.Val)
}

// TestParity runs every scenario against the fake and, only with
// DRAFT_DEPLOY_PARITY_AWS=1 (see docs/recovery/parity-runbook.md), against a
// disposable Lambda function in a dev account.
func TestParity(t *testing.T) {
	var awsT *awsTarget
	if os.Getenv(envEnable) != "" {
		env, err := loadAWSEnv(os.Getenv)
		if err != nil {
			t.Fatal(err)
		}
		awsT, err = newAWSTarget(context.Background(), env, false)
		if err != nil {
			t.Fatal(err)
		}
		awsRan = true
		t.Logf("AWS half enabled: profile=%s region=%s run=%s", env.Profile, env.Region, awsT.RunID())
	}
	for _, sc := range Scenarios() {
		t.Run(sc.Name, func(t *testing.T) {
			fobs := runOn(t, sc, newFakeTarget())
			var aobs *Obs
			switch {
			case sc.FakeOnly != "":
				t.Run("aws", func(t *testing.T) { t.Skip("solo fake: " + sc.FakeOnly) })
			case awsT == nil:
				t.Run("aws", func(t *testing.T) {
					t.Skip("AWS half disabled: set " + envEnable + "=1 (see docs/recovery/parity-runbook.md)")
				})
			default:
				aobs = runOn(t, sc, awsT)
			}
			compare(t, sc, fobs, aobs)
		})
	}
}

// TestParitySweep deletes functions left behind by an interrupted run. It needs
// both DRAFT_DEPLOY_PARITY_AWS=1 and DRAFT_DEPLOY_PARITY_SWEEP=1 and only touches
// functions with the prefix draft-deploy-parity- AND the tag draft-deploy-parity.
func TestParitySweep(t *testing.T) {
	if os.Getenv(envSweep) != "1" {
		t.Skip("set " + envSweep + "=1 (and " + envEnable + "=1) to delete leftovers; see the runbook")
	}
	env, err := loadAWSEnv(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	awsT, err := newAWSTarget(context.Background(), env, true)
	if err != nil {
		t.Fatal(err)
	}
	awsT.sweep(t)
}
