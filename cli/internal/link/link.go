// Package link holds the rules for IDs that come from a directory's .berth/project.json.
// The file travels with a repository, so its IDs are a convenience, never a decision: they
// fill gaps next to IDs that agree with them and never choose what a destructive command
// changes.
package link

import (
	"fmt"

	"github.com/evumi/berth/cli/catalog"
)

// IDs are the resources a link file or a command line names.
type IDs struct {
	Org, Project, Service, Env string
}

// Get returns the ID of a catalog parameter ("org", "project", "service" or "env").
func (i IDs) Get(name string) string {
	switch name {
	case "org":
		return i.Org
	case "project":
		return i.Project
	case "service":
		return i.Service
	case "env":
		return i.Env
	}
	return ""
}

// Fill completes the IDs the user named with the linked ones. A linked ID is used only while
// everything the user named above it is what the link names too: an environment linked for one
// service says nothing about another.
func (i IDs) Fill(given IDs) IDs {
	out := given
	if out.Org == "" {
		out.Org = i.Org
	}
	if i.Org != "" && out.Org != i.Org {
		return out
	}
	projectFits := given.Project == "" || given.Project == i.Project
	// A link without a service covers the whole project.
	serviceFits := given.Service == "" || i.Service == "" || given.Service == i.Service
	if given.Project == "" && serviceFits {
		out.Project = i.Project
	}
	if given.Service == "" && projectFits {
		out.Service = i.Service
	}
	if given.Env == "" && projectFits && serviceFits {
		out.Env = i.Env
	}
	return out
}

// NeedsExplicit reports whether the user has to name this parameter of cmd, because it is
// what a destructive command changes. The organization is only the scope, unless the command
// acts on the organization itself.
func NeedsExplicit(cmd catalog.Command, name string) bool {
	if !cmd.Destructive {
		return false
	}
	target := func(p catalog.Param) bool { return p.In == catalog.InPath || p.Required }
	found, other := false, false
	for _, p := range cmd.Params {
		if !target(p) {
			continue
		}
		if p.Name == name {
			found = true
		} else if p.In == catalog.InPath || p.EnvDefault != "" {
			other = true
		}
	}
	return found && (name != "org" || !other)
}

// ExplicitError explains why the linked ID was not used.
func ExplicitError(command, name string) error {
	return fmt.Errorf("%s changes or removes data and needs an explicit %s; .berth/project.json does not choose it", command, name)
}
