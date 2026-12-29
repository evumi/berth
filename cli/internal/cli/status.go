package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/evumi/berth/cli/catalog"
)

const statusHelp = `Show a service's status, instances, recent deployments, and domains in parallel:
  berth status [--org ORG] [--service SVC] [--env ENV] [--json] [--panel URL]

Uses Flags > BERTH_* env > .berth/project.json for defaults. Exits non-zero when the service or
every section fails.
`

type statusReport struct {
	Service          json.RawMessage `json:"service"`
	Instances        json.RawMessage `json:"instances,omitempty"`
	Deployments      json.RawMessage `json:"deployments,omitempty"`
	Domains          json.RawMessage `json:"domains,omitempty"`
	InstancesError   string          `json:"instances_error,omitempty"`
	DeploymentsError string          `json:"deployments_error,omitempty"`
	DomainsError     string          `json:"domains_error,omitempty"`
}

func statusCommand(ctx context.Context, args []string, out, errOut io.Writer) error {
	link := readProjectLink()
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { fmt.Fprint(errOut, statusHelp) }
	panel := fs.String("panel", os.Getenv("BERTH_PANEL"), "Panel origin URL")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	org := fs.String("org", os.Getenv("BERTH_ORG"), catalog.IDUsage("org"))
	service := fs.String("service", os.Getenv("BERTH_SERVICE"), catalog.IDUsage("service"))
	env := fs.String("env", os.Getenv("BERTH_ENV"), catalog.IDUsage("env"))
	asJSON := fs.Bool("json", false, "Print combined JSON report")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; run berth status --help")
	}
	s, err := configStore(*dir)
	if err != nil {
		return err
	}
	s.token = strings.TrimSpace(os.Getenv("BERTH_TOKEN"))
	normalized, err := s.resolvePanel(ctx, *panel, &link, errOut)
	if err != nil {
		return err
	}
	if err := link.fill("status", fs, map[string]*string{"org": org, "service": service, "env": env}, nil); err != nil {
		return err
	}
	if *org == "" {
		return errors.New("--org is required (or set BERTH_ORG or run berth link)")
	}
	if err := catalog.ValidID(*org); err != nil {
		return fmt.Errorf("--org: %w", err)
	}
	if *service == "" {
		return errors.New("--service is required (or set BERTH_SERVICE or run berth link)")
	}
	if err := catalog.ValidID(*service); err != nil {
		return fmt.Errorf("--service: %w", err)
	}
	if *env != "" {
		if err := catalog.ValidID(*env); err != nil {
			return fmt.Errorf("--env: %w", err)
		}
	}
	h := transport()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	// Warm credentials once before fanning out parallel calls.
	if _, err := accessToken(ctx, s, normalized, h); err != nil {
		return err
	}

	base := "/orgs/" + *org + "/services/" + *service
	envSuffix := ""
	if *env != "" {
		envSuffix = "?environment=" + url.QueryEscape(*env)
	}

	var report statusReport
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		b, err := callRaw(gctx, s, normalized, h, http.MethodGet, base, nil)
		if err != nil {
			return err
		}
		report.Service = b
		return nil
	})
	g.Go(func() error {
		b, err := callRaw(gctx, s, normalized, h, http.MethodGet, base+"/instances"+envSuffix, nil)
		if err != nil {
			report.InstancesError = sanitize(err.Error())
			return nil
		}
		report.Instances = b
		return nil
	})
	g.Go(func() error {
		b, err := callRaw(gctx, s, normalized, h, http.MethodGet, base+"/deployments"+envSuffix, nil)
		if err != nil {
			report.DeploymentsError = sanitize(err.Error())
			return nil
		}
		report.Deployments = b
		return nil
	})
	g.Go(func() error {
		b, err := callRaw(gctx, s, normalized, h, http.MethodGet, base+"/domains"+envSuffix, nil)
		if err != nil {
			report.DomainsError = sanitize(err.Error())
			return nil
		}
		report.Domains = b
		return nil
	})
	if err := g.Wait(); err != nil {
		return err
	}

	if *asJSON {
		b, err := json.Marshal(report)
		if err != nil {
			return err
		}
		err = printJSON(b, out)
		return errors.Join(err, report.failed())
	}
	return errors.Join(printStatusSummary(report, out), report.failed())
}

// failed turns a report without a single section into a failure, so a script does not take
// it for a healthy service. The sections already carry their own errors.
func (r statusReport) failed() error {
	if r.InstancesError != "" && r.DeploymentsError != "" && r.DomainsError != "" {
		return errors.New("could not read instances, deployments or domains: " + r.InstancesError)
	}
	return nil
}

func printStatusSummary(report statusReport, out io.Writer) error {
	var svc struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		Replicas int    `json:"replicas"`
		Paused   bool   `json:"paused"`
	}
	_ = json.Unmarshal(report.Service, &svc)
	state := "active"
	if svc.Paused {
		state = "paused"
	}
	fmt.Fprintf(out, "Service: %s (%s)  kind=%s  state=%s\n", sanitize(svc.Name), sanitize(svc.ID), sanitize(svc.Kind), state)

	// Domains
	if report.DomainsError != "" {
		fmt.Fprintf(out, "Domains: error (%s)\n", report.DomainsError)
	} else {
		var doms []struct {
			Hostname string `json:"hostname"`
		}
		unmarshalItems(report.Domains, &doms)
		if len(doms) == 0 {
			fmt.Fprintln(out, "Domains: none")
		} else {
			hosts := make([]string, 0, len(doms))
			for _, d := range doms {
				if d.Hostname != "" {
					hosts = append(hosts, "https://"+sanitize(d.Hostname))
				}
			}
			fmt.Fprintf(out, "Domains: %s\n", strings.Join(hosts, ", "))
		}
	}

	// Instances
	if report.InstancesError != "" {
		fmt.Fprintf(out, "Instances: error (%s)\n", report.InstancesError)
	} else {
		var insts []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			State  string `json:"state"`
			NodeID string `json:"node_id"`
		}
		unmarshalItems(report.Instances, &insts)
		fmt.Fprintf(out, "Instances (%d):\n", len(insts))
		for _, in := range insts {
			st := in.Status
			if st == "" {
				st = in.State
			}
			fmt.Fprintf(out, "  %-18s %-12s %s\n", sanitize(in.ID), sanitize(st), sanitize(in.NodeID))
		}
	}

	// Recent deployments (up to 5)
	if report.DeploymentsError != "" {
		fmt.Fprintf(out, "Deployments: error (%s)\n", report.DeploymentsError)
	} else {
		var deps []struct {
			ID        string `json:"id"`
			Status    string `json:"status"`
			CreatedAt string `json:"created_at"`
		}
		unmarshalItems(report.Deployments, &deps)
		limit := min(len(deps), 5)
		fmt.Fprintf(out, "Recent deployments (%d):\n", limit)
		for _, d := range deps[:limit] {
			fmt.Fprintf(out, "  %-18s %-12s %s\n", sanitize(d.ID), sanitize(d.Status), sanitize(d.CreatedAt))
		}
	}
	return nil
}

func unmarshalItems[T any](raw json.RawMessage, dst *[]T) {
	if len(raw) == 0 {
		return
	}
	if json.Unmarshal(raw, dst) == nil {
		return
	}
	var env struct {
		Items []T `json:"items"`
	}
	if json.Unmarshal(raw, &env) == nil {
		*dst = env.Items
	}
}
