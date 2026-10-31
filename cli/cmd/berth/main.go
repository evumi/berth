package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/evumi/berth/cli/internal/cli"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, version); err != nil {
		// A terminal's remote exit status becomes the CLI's own, without a message.
		var exit *cli.ExitError
		if errors.As(err, &exit) {
			if exit.Code > 0 && exit.Code < 256 {
				os.Exit(exit.Code)
			}
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "berth:", err)
		os.Exit(1)
	}
}
