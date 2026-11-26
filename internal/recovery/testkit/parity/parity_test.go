//go:build parity

package parity

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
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
func runOn(parent context.Context, t *testing.T, sc Scenario, tgt Target) *Obs {
	obs := &Obs{}
	t.Run(tgt.Name(), func(t *testing.T) {
		ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
		defer cancel()
		sc.Run(&Ctx{T: t, Ctx: ctx, Tgt: tgt, Cl: tgt.Client(), Obs: obs})
	})
	return obs
}

// TestParity runs every scenario against the fake and, only with
// DRAFT_DEPLOY_PARITY_AWS=1 (see docs/recovery/parity-runbook.md), against a
// disposable Lambda function in a dev account.
// environNames lists the names of the defined environment variables.
func environNames() []string {
	var out []string
	for _, kv := range os.Environ() {
		if i := strings.Index(kv, "="); i > 0 {
			out = append(out, kv[:i])
		}
	}
	return out
}

func TestParity(t *testing.T) {
	if os.Getenv(envSweep) == "1" {
		t.Fatal(envSweep + "=1 is exported: unset it. The sweep deletes the leftovers of every run in the account and must only run on its own (-run '^TestParitySweep$').")
	}
	// Global budget below the -timeout of the runbook (60m): when go test hits
	// its own timeout it panics and t.Cleanup does not run, leaving functions
	// (and provisioned concurrency) behind. With this deadline the calls fail
	// first and the cleanups run.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	var awsT *awsTarget
	if os.Getenv(envEnable) != "" {
		env, err := loadAWSEnv(os.Getenv, environNames())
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
			fobs := runOn(ctx, t, sc, newFakeTarget())
			var aobs *Obs
			switch {
			case sc.FakeOnly != "":
				t.Run("aws", func(t *testing.T) { t.Skip("solo fake: " + sc.FakeOnly) })
			case awsT == nil:
				t.Run("aws", func(t *testing.T) {
					t.Skip("AWS half disabled: set " + envEnable + "=1 (see docs/recovery/parity-runbook.md)")
				})
			default:
				aobs = runOn(ctx, t, sc, awsT)
			}
			rs, problems, notes := compare(sc, fobs, aobs)
			addRows(rs...)
			for _, n := range notes {
				t.Log(n)
			}
			for _, p := range problems {
				t.Error(p)
			}
		})
	}
}

// TestParitySweep deletes functions left behind by an interrupted run. It needs
// both DRAFT_DEPLOY_PARITY_AWS=1 and DRAFT_DEPLOY_PARITY_SWEEP=1 and only touches
// functions with the prefix draft-deploy-parity- AND the tag draft-deploy-parity.
func TestParitySweep(t *testing.T) {
	if pattern := flag.Lookup("test.run").Value.String(); os.Getenv(envSweep) == "1" && pattern != "^TestParitySweep$" && pattern != "TestParitySweep" {
		t.Fatalf("%s=1 with -run %q: the sweep must run alone (-run '^TestParitySweep$'), otherwise a normal run would sweep every run's functions", envSweep, pattern)
	}
	if os.Getenv(envSweep) != "1" {
		t.Skip("set " + envSweep + "=1 (and " + envEnable + "=1) to delete leftovers; see the runbook")
	}
	env, err := loadAWSEnv(os.Getenv, environNames())
	if err != nil {
		t.Fatal(err)
	}
	awsT, err := newAWSTarget(context.Background(), env, true)
	if err != nil {
		t.Fatal(err)
	}
	awsT.sweep(t)
}
