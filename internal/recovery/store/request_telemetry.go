package store

import (
	"context"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// traceRequest writes on the parent recovery.run (UpdateRun; a no-op outside a
// run) what the request resolution learned: deploy.request.hash, deploy.op.id
// once the request points at an operation, and deploy.resumed when the run is
// going to resume it. S3 owns no span or event in the catalog, so this is all it
// emits. It never changes the result of the resolution.
func traceRequest(ctx context.Context, hash, opID string, resume bool) {
	telemetry.UpdateRun(ctx, telemetry.RunInfo{RequestHash: hash, OpID: opID, Resumed: resume})
}
