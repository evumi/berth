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
		// A shell's own exit status is the command's; everything else is 1.
		var exit *cli.ErrTerminalExit
		if errors.As(err, &exit) && exit.Code > 0 {
			os.Exit(exit.Code)
		}
		fmt.Fprintln(os.Stderr, "berth:", err)
		os.Exit(1)
	}
}
