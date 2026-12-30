package deploy

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestDefinitionAtLiveRepo rebuilds a real service's definition at a real revision. It needs a checkout of the
// service repository and pkl, so it runs only when DRAFT_DEPLOY_LIVE_SERVICE_DIR and DRAFT_DEPLOY_LIVE_REVISION are set.
func TestDefinitionAtLiveRepo(t *testing.T) {
	dir := os.Getenv("DRAFT_DEPLOY_LIVE_SERVICE_DIR")
	rev := os.Getenv("DRAFT_DEPLOY_LIVE_REVISION")
	if dir == "" || rev == "" {
		t.Skip("set DRAFT_DEPLOY_LIVE_SERVICE_DIR and DRAFT_DEPLOY_LIVE_REVISION to run")
	}
	def, err := definitionAt(context.Background(), dir, rev, "dev", "776658659836", "us-east-2")
	if err != nil {
		t.Fatal(err)
	}
	if def.hash == "" || len(def.routes) == 0 {
		t.Fatalf("empty definition: %+v", def)
	}
	t.Logf("routes=%s hash=%s", strings.Join(def.routes, ", "), def.hash)
}
