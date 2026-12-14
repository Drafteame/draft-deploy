package pkgstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// Reads of package objects (the manifest and the ZIPs) are bounded by progress, not by total time:
// an attempt is cancelled when the response or the next bytes of the body do not arrive within
// packageReadIdleTimeout, so a slow download that keeps advancing finishes, and a read that hangs
// is sent again with the backoff of ratelimit.ReadPolicy.
const (
	packageReadIdleTimeout = 30 * time.Second
	packageReadAttempts    = 3
	// packageReadLogEvery is how long a read runs before it logs its progress, and the interval of the next lines.
	packageReadLogEvery = 10 * time.Second
)

// ErrReadStalled is a package read that got no response or no new bytes within the idle timeout.
var ErrReadStalled = errors.New("package read stalled")

var errStalled = errors.New("no progress")

type readTuning struct {
	idle, logEvery time.Duration
	policy         ratelimit.ReadPolicy
	logf           func(format string, args ...any)
}

func defaultReadTuning() readTuning {
	return readTuning{
		idle: packageReadIdleTimeout, logEvery: packageReadLogEvery,
		policy: ratelimit.ReadPolicy{Attempts: packageReadAttempts, Clock: ratelimit.RealClock{}},
		logf:   log.Warnf,
	}
}

// WithReadTuning returns a copy that reads packages with the given idle timeout, progress log
// interval, retry policy (a nil Clock is the real one) and log function (tests use it to avoid real waits).
func (s *Store) WithReadTuning(idle, logEvery time.Duration, p ratelimit.ReadPolicy, logf func(string, ...any)) *Store {
	c := *s
	if p.Clock == nil {
		p.Clock = ratelimit.RealClock{}
	}
	c.rd = readTuning{idle: idle, logEvery: logEvery, policy: p, logf: logf}
	return &c
}

// readObject gets key and hands its body to consume, up to the policy's attempts. A stalled attempt
// and a body that fails mid-read are sent again; a GetObject error is returned through mapGet (the
// SDK retryer already retried it); an error of consume that is not a body read is final.
func (s *Store) readObject(ctx context.Context, what, key string, mapGet func(error) error, consume func(*s3.GetObjectOutput, io.Reader) error) error {
	p := s.rd.policy
	for attempt := 1; ; attempt++ {
		retry, err := s.readAttempt(ctx, what, key, attempt, mapGet, consume)
		if err == nil || !retry {
			return err
		}
		if attempt >= p.Attempts {
			return fmt.Errorf("%w (after %d attempts)", err, attempt)
		}
		if serr := p.Clock.Sleep(ctx, p.Delay(attempt, err)); serr != nil {
			return err
		}
	}
}

func (s *Store) readAttempt(ctx context.Context, what, key string, attempt int, mapGet func(error) error, consume func(*s3.GetObjectOutput, io.Reader) error) (retry bool, err error) {
	actx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	w := &watchdog{}
	w.timer = time.AfterFunc(s.rd.idle, func() { w.fire(cancel) })
	defer w.timer.Stop()
	defer w.closeBody()

	var read atomic.Int64
	start := time.Now()
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(s.rd.logEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				s.rd.logf("still reading %s %s: %d bytes in %s (attempt %d of %d)", what, key, read.Load(), time.Since(start).Round(time.Second), attempt, s.rd.policy.Attempts)
			}
		}
	}()

	stalled := func(err error) error {
		return fmt.Errorf("%s %s: %w: no response or new bytes for %s: %v", what, key, ErrReadStalled, s.rd.idle, err)
	}
	res, err := s.s3.GetObject(actx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if context.Cause(actx) == errStalled && ctx.Err() == nil {
			return true, stalled(err)
		}
		return false, mapGet(err)
	}
	w.setBody(res.Body)
	defer res.Body.Close()
	w.touch(s.rd.idle)
	pr := &progressReader{r: ctxReader{actx, res.Body}, w: w, idle: s.rd.idle, n: &read}
	err = consume(res, pr)
	if err == nil {
		return false, nil
	}
	if context.Cause(actx) == errStalled && ctx.Err() == nil {
		return true, stalled(err)
	}
	return pr.err != nil && ctx.Err() == nil, err
}

// watchdog cancels an attempt and closes its body when no progress was made for the idle timeout.
type watchdog struct {
	mu      sync.Mutex
	timer   *time.Timer
	body    io.Closer
	expired bool
}

func (w *watchdog) fire(cancel context.CancelCauseFunc) {
	w.mu.Lock()
	w.expired = true
	b := w.body
	w.mu.Unlock()
	cancel(errStalled)
	if b != nil {
		_ = b.Close()
	}
}

func (w *watchdog) setBody(b io.Closer) {
	w.mu.Lock()
	w.body = b
	exp := w.expired
	w.mu.Unlock()
	if exp {
		_ = b.Close()
	}
}

func (w *watchdog) closeBody() {
	w.mu.Lock()
	b := w.body
	w.mu.Unlock()
	if b != nil {
		_ = b.Close()
	}
}

func (w *watchdog) touch(idle time.Duration) { w.timer.Reset(idle) }

// progressReader resets the idle timer on every read that brings bytes and remembers a read failure.
type progressReader struct {
	r    io.Reader
	w    *watchdog
	idle time.Duration
	n    *atomic.Int64
	err  error
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.n.Add(int64(n))
		p.w.touch(p.idle)
	}
	if err != nil && err != io.EOF {
		p.err = err
	}
	return n, err
}
