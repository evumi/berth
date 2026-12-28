package docker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// Teardown of deleted services and environments (ARCHITECTURE §17): containers by instance id
// (a start whose result the panel never saw), a service's volumes, an environment's network.

// teardownIDRE is a panel id as the panel lowercases it for Docker names: a prefix, '_', base32.
// No '-', so berth-<org>-<service>- names exactly one service's volumes.
var teardownIDRE = regexp.MustCompile(`^[a-z]+_[a-z0-9]{1,64}$`)

// teardownServiceIDRE also admits the org-scoped service ids (ids.NewService):
// svc_<org slug, 5-8 [a-z0-9]>_<6 base32>. Still no '-', so the prefix stays exact.
var teardownServiceIDRE = regexp.MustCompile(`^(?:[a-z]+_[a-z0-9]{1,64}|svc_[a-z0-9]{5,8}_[a-z2-7]{6})$`)

// ttlSet records short-lived string marks (removed instances, panel-stopped containers) and
// prunes expired entries on write.
type ttlSet struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func (s *ttlSet) add(key string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = map[string]time.Time{}
	}
	now := time.Now()
	for id, at := range s.entries {
		if now.Sub(at) > ttl {
			delete(s.entries, id)
		}
	}
	s.entries[key] = now
}

func (s *ttlSet) has(key string, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.entries[key]
	return ok && time.Since(at) <= ttl
}

func (s *ttlSet) delete(key string) {
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
}

// removedTTL is how long a removed instance id refuses RunContainer: longer than the command
// cache (10 min), so no duplicate of the start can arrive after it.
const removedTTL = time.Hour

func (r *Runtime) markRemoved(instanceID string)     { r.removed.add(instanceID, removedTTL) }
func (r *Runtime) wasRemoved(instanceID string) bool { return r.removed.has(instanceID, removedTTL) }

// panelStoppedTTL is how long a stop by the panel refuses the start-up check's restart of a
// cleanly exited container: the removal that follows a cancelled deployment comes within seconds.
const panelStoppedTTL = 5 * time.Minute

func (r *Runtime) markPanelStopped(instanceID string) { r.panelStopped.add(instanceID, panelStoppedTTL) }
func (r *Runtime) wasPanelStopped(instanceID string) bool {
	return r.panelStopped.has(instanceID, panelStoppedTTL)
}

// RemoveInstance force-removes every managed container of the instance. It holds the instance's
// lock, so a RunContainer of it that is still creating or starting finishes first and its
// container is removed here; a RunContainer that arrives later is refused.
func (r *Runtime) RemoveInstance(ctx context.Context, instanceID string) error {
	if !containerName.MatchString(instanceID) {
		return invalid("instance_id is invalid")
	}
	unlock := r.locks.lock("inst:" + instanceID)
	defer unlock()
	r.markRemoved(instanceID)
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelInstance+"="+instanceID),
	})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, c := range res.Items {
		if c.Labels[LabelInstance] != instanceID {
			continue
		}
		if _, err := r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove container: %w", err)
		}
		r.invalidateCgroupMeta(c.ID)
	}
	r.redactMu.Lock()
	delete(r.redact, instanceID)
	for _, c := range res.Items {
		if c.Labels[LabelInstance] == instanceID {
			delete(r.logRedactorCache, c.ID)
		}
	}
	r.redactGen++
	r.redactMu.Unlock()
	return nil
}

// VolumePrefix is the name prefix of a service's volumes (environmentID "": all environments),
// as the panel names them (deploy.dockerVolumeName). Ids must be panel ids.
func VolumePrefix(orgID, serviceID, environmentID string) (string, error) {
	if !teardownIDRE.MatchString(orgID) || !teardownServiceIDRE.MatchString(serviceID) {
		return "", invalid("org_id and service_id must be panel ids")
	}
	p := "berth-" + orgID + "-" + serviceID + "-"
	if environmentID != "" {
		if !teardownIDRE.MatchString(environmentID) {
			return "", invalid("environment_id must be a panel id")
		}
		p += environmentID + "-"
	}
	return p, nil
}

// RemoveVolumes removes the named volumes of one service (in one environment, or in all). A
// volume still used by a container is left and reported in the error, so the panel retries once
// the container is gone. It never removes anything outside the prefix.
func (r *Runtime) RemoveVolumes(ctx context.Context, req *agentpb.RemoveVolumes) ([]string, error) {
	prefix, err := VolumePrefix(req.GetOrgId(), req.GetServiceId(), req.GetEnvironmentId())
	if err != nil {
		return nil, err
	}
	res, err := r.cli.VolumeList(ctx, client.VolumeListOptions{Filters: client.Filters{}.Add("name", prefix)})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var names []string
	for _, v := range res.Items {
		if strings.HasPrefix(v.Name, prefix) && len(v.Name) > len(prefix) {
			names = append(names, v.Name)
		}
	}
	sort.Strings(names)
	var removed []string
	var errs []error
	for _, n := range names {
		_, err := r.cli.VolumeRemove(ctx, n, client.VolumeRemoveOptions{})
		switch {
		case err == nil:
			removed = append(removed, n)
		case cerrdefs.IsNotFound(err):
		case cerrdefs.IsConflict(err):
			errs = append(errs, fmt.Errorf("volume %s is still in use by a container", n))
		default:
			errs = append(errs, fmt.Errorf("remove volume %s: %w", n, err))
		}
	}
	return removed, errors.Join(errs...)
}

// RemoveNetwork removes berth-<environment_id> when it belongs to the org and environment and no
// container is attached (a missing network is fine).
func (r *Runtime) RemoveNetwork(ctx context.Context, req *agentpb.RemoveNetwork) error {
	org, env := req.GetOrgId(), req.GetEnvironmentId()
	if !teardownIDRE.MatchString(org) || !teardownIDRE.MatchString(env) {
		return invalid("org_id and environment_id must be panel ids")
	}
	name := NetworkPrefix + env
	unlock := r.locks.lock("net:" + name)
	defer unlock()
	n, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect network %s: %w", name, err)
	}
	l := n.Network.Labels
	if l[LabelManaged] != "1" || l["berth.org"] != org || !strings.EqualFold(l["berth.env"], env) {
		return fmt.Errorf("network %s does not belong to this environment", name)
	}
	if len(n.Network.Containers) > 0 {
		return fmt.Errorf("network %s still has %d container(s) attached", name, len(n.Network.Containers))
	}
	if _, err := r.cli.NetworkRemove(ctx, name, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove network %s: %w", name, err)
	}
	return nil
}
