package compose

import (
	"fmt"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// shareVolumes turns a named volume that several services mount into one shared volume
// (core.CheckVolumeShares, ARCHITECTURE "Shared volumes"). Services linked by shared volumes form
// a group; its owner is the first service of the group in creation order (dependencies first,
// then by name) that mounts every volume the group shares, and the others mount the owner's
// volumes. A group without such a service cannot be shared and is a problem. The shares are
// recorded on the followers (Planned.sharedFrom) and become Volume.FromService in Apply, once
// the owner has an id. named lists, per compose service, the file's named volumes it mounts
// (an anonymous volume became a name of its own service and is never shared).
func shareVolumes(order []*Planned, named map[string]map[string]bool) ([]Warning, []Problem) {
	users := map[string][]int{} // volume name -> indexes into order, each service once
	for i, p := range order {
		for _, v := range p.Service.Volumes {
			if !named[p.ComposeName][v.Name] {
				continue
			}
			if u := users[v.Name]; len(u) == 0 || u[len(u)-1] != i {
				users[v.Name] = append(users[v.Name], i)
			}
		}
	}
	parent := make([]int, len(order))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}
	var shared []string
	for _, n := range sortedKeys(users) {
		if u := users[n]; len(u) > 1 {
			shared = append(shared, n)
			for _, i := range u[1:] {
				parent[find(i)] = find(u[0])
			}
		}
	}
	groups := map[int][]string{} // root -> shared volume names, sorted
	for _, n := range shared {
		r := find(users[n][0])
		groups[r] = append(groups[r], n)
	}
	var warns []Warning
	var probs []Problem
	for i := range order { // groups in creation order of their first service
		if find(i) != i || len(groups[i]) == 0 {
			continue
		}
		vols := groups[i]
		var members []int
		for j := range order {
			if find(j) == i {
				members = append(members, j)
			}
		}
		owner := -1
		for _, j := range members {
			if mountsAll(order[j], vols) {
				owner = j
				break
			}
		}
		if owner < 0 {
			probs = append(probs, Problem{Message: fmt.Sprintf("volumes %s are shared by %s, but none of these services mounts all of them; Berth shares the volumes of one service with the others, so one service must mount every volume the group shares",
				strings.Join(vols, ", "), composeNames(order, members))})
			continue
		}
		var followers []int
		for _, j := range members {
			if j == owner {
				continue
			}
			followers = append(followers, j)
			f := order[j]
			for _, v := range f.Service.Volumes {
				if slices.Contains(vols, v.Name) {
					if f.sharedFrom == nil {
						f.sharedFrom = map[string]string{}
					}
					f.sharedFrom[v.Name] = order[owner].ComposeName
				}
			}
		}
		what, it := "volume "+vols[0]+" is", "it"
		if len(vols) > 1 {
			what, it = "volumes "+strings.Join(vols, ", ")+" are", "them"
		}
		warns = append(warns, Warning{Service: order[owner].ComposeName, Key: "volumes", Message: fmt.Sprintf("%s shared: %s owns %s and %s mount%s %s; they run on %s's node, one replica each; %s",
			what, order[owner].ComposeName, it, composeNames(order, followers), plural(len(followers)), it, order[owner].ComposeName, core.SharedVolumeLocks)})
	}
	return warns, probs
}

func mountsAll(p *Planned, vols []string) bool {
	for _, n := range vols {
		if !slices.ContainsFunc(p.Service.Volumes, func(v core.Volume) bool { return v.Name == n }) {
			return false
		}
	}
	return true
}

func composeNames(order []*Planned, idx []int) string {
	out := make([]string, len(idx))
	for i, j := range idx {
		out[i] = order[j].ComposeName
	}
	return strings.Join(out, ", ")
}

// plural is the verb ending for n subjects ("mounts" / "mount").
func plural(n int) string {
	if n == 1 {
		return "s"
	}
	return ""
}

// withShares returns p's service with its shared volumes pointing at their owners (ids by
// compose name); a planned service that shares nothing is returned as it is.
func withShares(p *Planned, ids map[string]string) (core.Service, error) {
	svc := p.Service
	if len(p.sharedFrom) == 0 {
		return svc, nil
	}
	svc.Volumes = slices.Clone(svc.Volumes)
	for i, v := range svc.Volumes {
		owner, ok := p.sharedFrom[v.Name]
		if !ok {
			continue
		}
		id := ids[owner]
		if id == "" {
			return svc, fmt.Errorf("service %s: volume %s: its owner %s was not created", p.ComposeName, v.Name, owner)
		}
		svc.Volumes[i].FromService = id
	}
	return svc, nil
}

// checkShares validates the plan's shares as the service API does (core.CheckVolumeShares),
// with the compose names standing in for the ids the services do not have yet.
func checkShares(plan *Plan, projectID string) []Problem {
	ids := map[string]string{}
	for _, p := range plan.Services {
		ids[p.ComposeName] = "compose:" + p.ComposeName
	}
	all := make([]core.Service, 0, len(plan.Services))
	for _, p := range plan.Services {
		s, err := withShares(p, ids)
		if err != nil {
			return []Problem{{Service: p.ComposeName, Message: err.Error()}}
		}
		s.ID, s.ProjectID = ids[p.ComposeName], projectID
		all = append(all, s)
	}
	var probs []Problem
	for i := range all {
		if err := core.CheckVolumeShares(&all[i], all); err != nil {
			probs = append(probs, Problem{Service: plan.Services[i].ComposeName, Message: err.Error()})
		}
	}
	return probs
}
