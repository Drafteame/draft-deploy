// Command opsapi-poc runs the read-only HTTP API proof of concept on a laptop.
// It is not part of the release (goreleaser builds main.go only).
//
// It uses SIMULATED, unverified identity headers, so it only listens on
// loopback. It reads the state table of one stage with the caller's AWS
// credentials, through a client that refuses every write:
//
//	go run ./cmd/opsapi-poc --stage dev --account 123456789012 --state-table draft_deploy_state --profile draftea-dev
//	curl -H 'X-Opsapi-Sim-User: me@example.com' -H 'X-Opsapi-Sim-Permissions: deploys.read' \
//	  localhost:8088/v1/stages/dev/services/platform-test/status
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	pkgaws "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/opsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "opsapi-poc:", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8088", "loopback address to listen on")
	stage := flag.String("stage", "dev", "stage served")
	account := flag.String("account", "", "AWS account id of the stage (required)")
	table := flag.String("state-table", "", "state table of the stage (required)")
	profile := flag.String("profile", "", "AWS profile (default chain when empty)")
	flag.Parse()
	if *account == "" || *table == "" {
		return errors.New("--account and --state-table are required")
	}
	if err := requireLoopback(*listen); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := pkgaws.LoadConfig(ctx, *profile)
	if err != nil {
		return err
	}
	ro := opsapi.ReadOnlyDynamoDB{R: awsclient.DynamoDB(cfg)}
	st, err := store.New(ro, *table)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	srv, err := opsapi.New(opsapi.Config{
		Auth:   opsapi.SimulatedAuthenticator{},
		Policy: opsapi.Policy{ReadPermission: "deploys.read", AllowSimulated: true},
		Audit:  opsapi.SlogAudit{Logger: logger},
		Logger: logger,
		Backends: map[string]opsapi.Backend{
			*stage: {Account: *account, Region: cfg.Region, Store: st, Table: *table, Scanner: ro},
		},
	})
	if err != nil {
		return err
	}

	_, port, _ := net.SplitHostPort(*listen)
	hs := &http.Server{Addr: *listen, Handler: hostGuard(port, srv), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	logger.Warn("opsapi-poc: SIMULATED identity, loopback only", "listen", *listen, "stage", *stage)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// requireLoopback refuses any address that is not a loopback IP: the identity
// headers are not verified, so nothing off this machine may reach the server.
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--listen: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--listen %q: the POC uses simulated identity and only listens on a loopback IP", addr)
	}
	return nil
}

// hostGuard refuses any request whose Host is not a loopback name of this port. Binding to loopback does not stop DNS
// rebinding: a page whose hostname resolves to 127.0.0.1 is same-origin with the server and could send the simulated
// identity headers. The Host it sends is its own name, so checking it closes that path.
func hostGuard(port string, next http.Handler) http.Handler {
	allowed := map[string]bool{
		net.JoinHostPort("127.0.0.1", port): true,
		net.JoinHostPort("localhost", port): true,
		net.JoinHostPort("::1", port):       true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed[r.Host] {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}
