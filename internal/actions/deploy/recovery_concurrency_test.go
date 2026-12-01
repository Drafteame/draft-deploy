package deploy

import (
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"context"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func TestResolveConcurrency(t *testing.T) {
	t.Parallel()
	pkl := func(n int) *config.RolloutSettings { return &config.RolloutSettings{Concurrency: &n} }
	for name, tc := range map[string]struct {
		flag    int
		cfg     *config.RolloutSettings
		want    int
		wantErr bool
	}{
		"default":               {want: 10},
		"flag":                  {flag: 4, want: 4},
		"service.pkl":           {cfg: pkl(7), want: 7},
		"flag wins over config": {flag: 3, cfg: pkl(7), want: 3},
		"max":                   {flag: 25, want: 25},
		"flag too big":          {flag: 26, wantErr: true},
		"flag negative":         {flag: -1, wantErr: true},
		"config too big":        {cfg: pkl(26), wantErr: true},
		"config zero":           {cfg: pkl(0), wantErr: true},
	} {
		got, err := resolveConcurrency(tc.flag, tc.cfg)
		if (err != nil) != tc.wantErr || (err == nil && got != tc.want) {
			t.Errorf("%s: got %d, %v", name, got, err)
		}
	}
}

// --concurrency in the classic mode is refused before any dependency is touched.
func TestConcurrencyWithoutRecoveryFailsBeforeAnyCall(t *testing.T) {
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
		t.Fatal("a dependency was called before the refusal")
		return awssdk.Config{}, nil
	}}
	err := ExecWith(t.Context(), Options{Concurrency: 5}, deps)
	if err == nil || !strings.Contains(err.Error(), "--concurrency needs --state-table and --package-bucket") {
		t.Fatalf("err = %v", err)
	}
}
