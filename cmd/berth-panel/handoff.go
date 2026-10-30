package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/evumi/berth/internal/panel/handoff"
)

func handoffCommand(args []string, out io.Writer) (bool, error) {
	if len(args) == 0 || args[0] != "handoff-proxy" {
		return false, nil
	}
	f := flag.NewFlagSet("handoff-proxy", flag.ContinueOnError)
	f.SetOutput(out)
	path := f.String("config", "", "private operator JSON config file")
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, err
	}
	if *path == "" || f.NArg() != 0 {
		return true, errors.New("--config is required; no positional arguments")
	}
	info, err := os.Stat(*path)
	if err != nil {
		return true, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return true, errors.New("handoff config must be a private regular file (mode 0600)")
	}
	b, err := os.ReadFile(*path)
	if err != nil {
		return true, err
	}
	var c handoff.Config
	if err = json.Unmarshal(b, &c); err != nil {
		return true, errors.New("invalid handoff configuration")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	err = handoff.Serve(ctx, c)
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return true, err
}
