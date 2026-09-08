package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Drafteame/draft-deploy/cmd/commands"
	"github.com/Drafteame/draft-deploy/cmd/commands/deploy"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

func main() {
	log.Info("draft-deploy starting")
	// Set up context with signal handling
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := commands.GetCmd()

	cmd.AddCommand(deploy.GetCmd())

	if err := cmd.ExecuteContext(ctx); err != nil {
		log.Exit(1, err.Error())
	}
}
