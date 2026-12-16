package opsapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
)

// Backend is the recorded state of one stage: where it lives and how to read it.
// The account and region come from the server configuration, never from the
// request, so a caller cannot point the API at another account.
type Backend struct {
	Account, Region string
	// Store is the state table of the stage, built over ReadOnlyDynamoDB.
	Store recoverpkg.StatusStore
	// Table and Scanner serve the blocked list; Scanner nil disables it.
	Table   string
	Scanner awsapi.DynamoDBScanner
}

// Config wires a Server.
type Config struct {
	Auth     Authenticator
	Policy   Policy
	Audit    AuditSink
	Backends map[string]Backend // keyed by stage
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Logger receives internal errors, which the caller never sees.
	Logger *slog.Logger
	// ReadTimeout bounds each request's reads; defaults to 10s.
	ReadTimeout time.Duration
}

// Server is the read-only HTTP API.
type Server struct {
	cfg Config
	mux *http.ServeMux
}

var (
	serviceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	stageName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// New returns a Server.
func New(cfg Config) (*Server, error) {
	if cfg.Auth == nil || cfg.Audit == nil || cfg.Logger == nil {
		return nil, errors.New("opsapi: Auth, Audit and Logger are required")
	}
	if len(cfg.Backends) == 0 {
		return nil, errors.New("opsapi: at least one stage backend is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = 10 * time.Second
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("GET /v1/stages/{stage}/services/{service}/status", s.read("status", s.serviceStatus))
	s.mux.HandleFunc("GET /v1/stages/{stage}/blocked", s.read("blocked", s.blocked))
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.mux.ServeHTTP(w, r)
}

// apiError is an error the caller may see: a stable code and an HTTP status.
type apiError struct {
	status int
	code   string
}

func (e *apiError) Error() string { return e.code }

var (
	errNotFound   = &apiError{http.StatusNotFound, "not_found"}
	errBadRequest = &apiError{http.StatusBadRequest, "bad_request"}
	errInternal   = &apiError{http.StatusInternalServerError, "internal"}
)

type readFunc func(ctx context.Context, b Backend, stage, service string) (any, error)

// read wraps a read route: authenticate, validate, authorize, read, audit. The
// order matters: nothing is read before the caller is known and allowed, and
// every outcome is audited exactly once.
func (s *Server) read(route string, fn readFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := AuditRecord{
			At: s.cfg.Now().UTC(), RequestID: newRequestID(), Action: ActionRead, Route: route,
			Stage: r.PathValue("stage"), Service: r.PathValue("service"),
		}
		w.Header().Set("X-Request-Id", rec.RequestID)
		defer func() { s.cfg.Audit.Record(r.Context(), rec) }()

		fail := func(e *apiError, reason string) {
			rec.Allowed, rec.Reason, rec.HTTPStatus = false, reason, e.status
			writeJSON(w, e.status, map[string]string{"error": e.code, "requestId": rec.RequestID})
		}

		who, err := s.cfg.Auth.Authenticate(r)
		if err != nil {
			fail(&apiError{http.StatusUnauthorized, "unauthenticated"}, "unauthenticated")
			return
		}
		rec.Subject, rec.Email, rec.Simulated = who.Subject, who.Email, who.Simulated

		if !stageName.MatchString(rec.Stage) || (rec.Service != "" && !serviceName.MatchString(rec.Service)) {
			fail(errBadRequest, "invalid stage or service name")
			return
		}
		d := s.cfg.Policy.Authorize(who, ActionRead)
		if !d.Allow {
			fail(&apiError{http.StatusForbidden, "forbidden"}, d.Reason)
			return
		}
		b, ok := s.cfg.Backends[rec.Stage]
		if !ok {
			fail(errNotFound, d.Reason+"; unknown stage")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ReadTimeout)
		defer cancel()
		body, err := fn(ctx, b, rec.Stage, rec.Service)
		if err != nil {
			var ae *apiError
			if !errors.As(err, &ae) {
				s.cfg.Logger.ErrorContext(ctx, "opsapi read failed", "requestId", rec.RequestID, "route", route, "error", err)
				ae = errInternal
			}
			fail(ae, d.Reason+"; "+ae.code)
			return
		}
		rec.Allowed, rec.Reason, rec.HTTPStatus = true, d.Reason, http.StatusOK
		writeJSON(w, http.StatusOK, body)
	}
}

func (s *Server) serviceStatus(ctx context.Context, b Backend, stage, service string) (any, error) {
	return recoverpkg.NewStatusReader(b.Store, nil, "", s.cfg.Now).Service(ctx, recoverpkg.StatusRequest{
		Account: b.Account, Region: b.Region, Service: service, Stage: stage,
	})
}

func (s *Server) blocked(ctx context.Context, b Backend, _, _ string) (any, error) {
	if b.Scanner == nil || b.Table == "" {
		return nil, errNotFound
	}
	rep, err := recoverpkg.NewStatusReader(b.Store, b.Scanner, b.Table, s.cfg.Now).Blocked(ctx)
	if err != nil {
		return nil, err
	}
	return rep, nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
