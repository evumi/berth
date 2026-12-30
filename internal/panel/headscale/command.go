package headscale

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"syscall"
)

var containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// Command is "berth-panel headscale". It prints one JSON object; progress goes to stderr, the
// unit's journal.
func Command(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("headscale", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("op", "", "describe, preflight, status, apikey, cleanup, install, upgrade, rollback, restart, cert or recover")
	container := fs.String("container", "berth-headscale", "the Headscale container's name")
	input := fs.String("input", "", "file with the operation's JSON input; it is deleted when read")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || !containerName.MatchString(*container) {
		return errors.New("headscale needs --op and a valid --container")
	}
	var in Input
	if *input != "" {
		raw, err := readRegular(*input)
		// It can hold a private key.
		_ = os.Remove(*input)
		if err != nil {
			return fmt.Errorf("read the input: %w", err)
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return errors.New("the input is not valid JSON")
		}
	}
	h := &Helper{Docker: Moby{}, Container: *container, Log: func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }}
	// A shutdown ends the operation here and now; recover settles it after the start.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP)
	defer stop()
	var res any = struct{}{}
	var err error
	switch *name {
	case "describe":
		res, err = h.Describe(ctx)
	case "preflight":
		res, err = h.Preflight(ctx)
	case "status":
		res, err = h.Status()
	case "apikey":
		res, err = h.APIKey(ctx, in)
	case "cleanup":
		err = h.Cleanup(ctx, in)
	case "install":
		err = h.Install(ctx, in)
	case "upgrade":
		err = h.Upgrade(ctx, in)
	case "rollback":
		err = h.Rollback(ctx, in)
	case "restart":
		err = h.Restart(ctx, in)
	case "cert":
		err = h.Certificate(ctx, in)
	case "recover":
		err = h.Recover(ctx)
	default:
		return errors.New("headscale --op is unknown")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}
