package prepare

import (
	"runtime"
	"testing"
)

func TestBuildWorkers(t *testing.T) {
	cpus := runtime.NumCPU()
	for _, tc := range []struct {
		name      string
		opt       int
		env       string
		functions int
		want      int
	}{
		{"option wins over the environment", 3, "7", 70, 3},
		{"environment when there is no option", 0, "7", 70, 7},
		{"one per CPU by default", 0, "", 1000, cpus},
		{"an invalid environment is the default", 0, "many", 1000, cpus},
		{"never more than the functions", 0, "64", 5, 5},
		{"at least one", 0, "", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(BuildWorkersEnv, tc.env)
			if got := buildWorkers(Options{BuildWorkers: tc.opt}, tc.functions); got != tc.want {
				t.Fatalf("buildWorkers = %d, want %d", got, tc.want)
			}
		})
	}
}
