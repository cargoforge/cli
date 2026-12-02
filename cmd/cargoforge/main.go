// Command cargoforge deploys docker-compose.yml apps to CargoForge.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/cargoforge/cli/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.NewApp().Run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
