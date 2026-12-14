package deploy

import (
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

// LogLimiterSummaryAtExit makes the process log, when it closes by returning or by any log.Exit, one line per API
// that the Lambda limiter saw (nothing when no client was built). It lives here because only cmd/ and
// internal/actions/ may import the recovery packages.
func LogLimiterSummaryAtExit() {
	log.AtExit(func() {
		for _, line := range lambdaclient.Summary() {
			log.Info(line)
		}
	})
}
