package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Drafteame/draft-deploy/cmd/commands"
	"github.com/Drafteame/draft-deploy/cmd/commands/deploy"
	plancommand "github.com/Drafteame/draft-deploy/cmd/commands/plan"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/pkg/otel"
)

func main() {
	// Set up context with signal handling
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Opt-in tracing (DRAFT_DEPLOY_OTEL_ENABLED=true); a no-op otherwise.
	// Commands exit through log.Exit*, so the flush is registered as an exit
	// hook rather than deferred: a failed deploy must still export its spans.
	ctx, shutdownTracing := otel.Init(ctx, commands.Version)
	log.AtExit(func() { shutdownTracing(context.Background()) })
	defer shutdownTracing(context.Background())

	cmd := commands.GetCmd()

	cmd.AddCommand(deploy.GetCmd())
	cmd.AddCommand(plancommand.GetCmd())

	// One line per API the Lambda limiter saw, when the process closes (see the function).
	deploy.LogLimiterSummaryAtExit()

	err := cmd.ExecuteContext(ctx)
	log.RunAtExit()
	if err != nil {
		log.Exit(1, err.Error())
	}
}
