package pkgstore

import (
	"fmt"
	"sync"
)

// progressEvery is how many ZIPs pass between two progress lines of an upload or a verify.
const progressEvery = 10

func mb(n int64) float64 { return float64(n) / (1 << 20) }

// LogProgress is the listener of WithProgress that writes the lines of the deploy log through emit: one when the upload starts
// (`upload: 70 zips, 720 MB`), then about every ten ZIPs (`upload: 40/70 zips, 410/720 MB`), and the same for the verify of ZIPs
// already in S3 (`verify: 40/70 zips, 410 MB`). The ZIP count of a small package writes no progress line. status says where
// the latest operation is, for a heartbeat ("" before anything moved).
func LogProgress(emit func(string)) (listener func(Progress), status func() string) {
	var mu sync.Mutex
	var last Progress
	listener = func(p Progress) {
		mu.Lock()
		last = p
		mu.Unlock()
		switch {
		case p.Op == "upload" && p.Done == 0:
			emit(fmt.Sprintf("upload: %d zips, %.0f MB", p.Total, mb(p.TotalBytes)))
		case p.Op == "upload" && p.Done%progressEvery == 0 && p.Done < p.Total:
			emit(fmt.Sprintf("upload: %d/%d zips, %.0f/%.0f MB", p.Done, p.Total, mb(p.Bytes), mb(p.TotalBytes)))
		case p.Op == "verify" && p.Total >= 2*progressEvery && p.Done%progressEvery == 0 && p.Done < p.Total:
			emit(fmt.Sprintf("verify: %d/%d zips, %.0f MB", p.Done, p.Total, mb(p.Bytes)))
		}
	}
	status = func() string {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case last.Op == "upload":
			return fmt.Sprintf("upload: %d/%d zips, %.0f/%.0f MB", last.Done, last.Total, mb(last.Bytes), mb(last.TotalBytes))
		case last.Op == "verify":
			return fmt.Sprintf("verify: %d/%d zips, %.0f MB", last.Done, last.Total, mb(last.Bytes))
		}
		return ""
	}
	return listener, status
}
