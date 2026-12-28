package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type localConfig struct {
	CurrentPanel string `json:"current_panel"`
}

func configStore(dir string) (store, error) {
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return store{}, err
		}
		dir = filepath.Join(base, "berth")
	}
	return store{dir: dir}, nil
}

func (s store) configuredPanel() (string, error) {
	if err := privateDir(s.dir); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(s.dir, "config.json"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var cfg localConfig
	if json.Unmarshal(b, &cfg) == nil {
		panel, err := normalizePanel(cfg.CurrentPanel)
		if err == nil && panel == cfg.CurrentPanel {
			return panel, nil
		}
	}
	return "", errors.New("invalid local config; run berth panel use <URL> to save a default again")
}

func (s store) savePanel(panel string) error {
	b, err := json.MarshalIndent(localConfig{CurrentPanel: panel}, "", "  ")
	if err != nil {
		return err
	}
	return s.writeFile(filepath.Join(s.dir, "config.json"), append(b, '\n'))
}

// Pin a legacy single login once. A selected panel remains selected even after
// logout, so removing credentials never silently redirects work to another panel.
func (s store) defaultPanel(ctx context.Context) (string, error) {
	// Lock-free fast path: read config.json directly before taking config.json.lock.
	// The lock is only needed when migrating a legacy single-login layout.
	panel, err := s.configuredPanel()
	if err != nil || panel != "" {
		return panel, err
	}
	unlock, err := s.lockFile(ctx, filepath.Join(s.dir, "config.json.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	panel, err = s.configuredPanel()
	if err != nil || panel != "" {
		return panel, err
	}
	panel, err = s.savedPanel()
	if err != nil {
		return "", err
	}
	if err := s.savePanel(panel); err != nil {
		return "", fmt.Errorf("save default panel: %w", err)
	}
	return panel, nil
}

func (s store) initializeDefault(ctx context.Context) error {
	_, err := s.defaultPanel(ctx)
	if errors.Is(err, errNoSavedPanel) || errors.Is(err, errMultiplePanels) {
		return nil
	}
	return err
}

const panelHelp = `Local panel selection:
  berth panel list                 List saved logins and mark the default
  berth panel current              Show the persisted default panel
  berth panel use <URL>            Save a logged-in panel as the default

All accept --config-dir DIR (or BERTH_CONFIG_DIR).
--panel and BERTH_PANEL override ordinary commands without changing this default.
`

func panelCommand(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, panelHelp)
		return nil
	}
	op := args[0]
	if op != "list" && op != "current" && op != "use" {
		return errors.New("unknown panel command; run berth help panel")
	}
	fs := flag.NewFlagSet("panel "+op, flag.ContinueOnError)
	fs.SetOutput(errOut)
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Configuration directory")
	args = args[1:]
	target := ""
	// Accept the customary `panel use URL --config-dir DIR` as well as flags first.
	if op == "use" && len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		target, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, panelHelp)
			return nil
		}
		return err
	}
	if op == "use" && target == "" && fs.NArg() == 1 {
		target = fs.Arg(0)
	} else if fs.NArg() != 0 {
		return errors.New("unexpected arguments; run berth help panel")
	}
	s, err := configStore(*dir)
	if err != nil {
		return err
	}
	if op == "use" {
		panel, err := normalizePanel(target)
		if err != nil {
			return errors.New("use berth panel use <URL> with a saved panel origin")
		}
		unlock, err := s.lock(ctx, panel)
		if err != nil {
			return err
		}
		defer unlock()
		if _, err := s.read(panel); err != nil {
			return err
		}
		unlockConfig, err := s.lockFile(ctx, filepath.Join(s.dir, "config.json.lock"))
		if err != nil {
			return err
		}
		defer unlockConfig()
		if err := s.savePanel(panel); err != nil {
			return err
		}
		fmt.Fprintf(out, "Default panel: %s\n", panel)
		if os.Getenv("BERTH_PANEL") != "" {
			fmt.Fprintln(errOut, "BERTH_PANEL is set and still overrides the saved default; unset it to use this selection.")
		}
		return nil
	}
	current, err := s.defaultPanel(ctx)
	if op == "current" {
		if err != nil {
			return err
		}
		fmt.Fprintln(out, current)
		return nil
	}
	if err != nil && !errors.Is(err, errNoSavedPanel) && !errors.Is(err, errMultiplePanels) {
		return err
	}
	panels, err := s.savedPanels()
	if err != nil {
		return err
	}
	type entry struct {
		Panel    string `json:"panel"`
		Current  bool   `json:"current"`
		SignedIn bool   `json:"signed_in"`
	}
	entries := []entry{}
	found := false
	for _, panel := range panels {
		entries = append(entries, entry{panel, panel == current, true})
		found = found || panel == current
	}
	if current != "" && !found {
		entries = append(entries, entry{current, true, false})
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(entries)
}
