package core

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Shared volumes (ARCHITECTURE "Shared volumes"). A service may mount a volume of another
// service of its project (Volume.FromService): the owner's engine volume in the deployment's
// environment, named for the owner, so a preview never mounts production's. The model is a
// star: one owner, any number of followers, each follower sharing the volumes of one owner and
// owning no volume another service shares. Both sides run one replica, on the owner's node.

// SharedVolumeLocks is what a shared volume does not give on a gVisor node: fcntl and flock locks
// live in each sandbox's own kernel and never reach the host, so two services see each other's
// files but not each other's locks. SQLite and other embedded databases rely on those locks and
// corrupt when two services open one (also when the second only reads a WAL database).
const SharedVolumeLocks = "on gVisor nodes each service keeps its own file locks, so only one service may open a SQLite or other embedded database on a shared volume"

// VolumeShareError is a refused share. Its message is user-safe (names and ids, no values).
type VolumeShareError struct{ Msg string }

func (e *VolumeShareError) Error() string { return e.Msg }
func (e *VolumeShareError) Unwrap() error { return ErrInvalid }

func shareErr(format string, a ...any) error {
	return &VolumeShareError{Msg: fmt.Sprintf(format, a...)}
}

// serviceIDRe bounds Volume.FromService before it is looked up: an id never has '-', so the
// owner's engine volume prefix berth-<org>-<owner>-<env>- stays exact.
var serviceIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,79}$`)

// ValidVolumeOwnerID reports whether id has the form of a service id (FromService).
func ValidVolumeOwnerID(id string) bool { return serviceIDRe.MatchString(id) }

// KeepsData reports whether s stores data on the node it runs on: volumes, a database, an
// embedded DuckDB. It never runs on an Ephemeral node, which goes away with everything on it.
func (s *Service) KeepsData() bool {
	return s.Stateful || len(s.Volumes) > 0 || s.Source.Type == SourceDatabase || s.DuckDB != nil
}

// SharesVolumes reports whether s mounts a volume of another service.
func (s *Service) SharesVolumes() bool {
	return slices.ContainsFunc(s.Volumes, func(v Volume) bool { return v.FromService != "" })
}

// VolumeOwner is the service whose volumes s mounts ("" when it mounts none). Validation keeps
// it to one service; the first entry decides for a row that predates that.
func (s *Service) VolumeOwner() string {
	for _, v := range s.Volumes {
		if v.FromService != "" {
			return v.FromService
		}
	}
	return ""
}

// OwnVolumes are the volumes named for s itself: the ones it creates, backs up, moves and
// removes. A shared entry belongs to its owner.
func (s *Service) OwnVolumes() []Volume {
	var out []Volume
	for _, v := range s.Volumes {
		if v.FromService == "" {
			out = append(out, v)
		}
	}
	return out
}

// HasOwnVolumes reports whether s has a volume of its own.
func (s *Service) HasOwnVolumes() bool {
	return slices.ContainsFunc(s.Volumes, func(v Volume) bool { return v.FromService == "" })
}

// VolumeFollowers are the services of all (not being deleted) that mount a volume of ownerID.
func VolumeFollowers(ownerID string, all []Service) []Service {
	var out []Service
	for _, s := range all {
		if s.ID != ownerID && !s.Deleting && s.VolumeOwner() == ownerID {
			out = append(out, s)
		}
	}
	return out
}

// shareable is why s cannot take part in a share ("" when it can): only app services built from
// an image or Git run as plain containers whose volumes Berth places and removes as one.
func shareable(s *Service) string {
	switch {
	case s.Platform != "":
		return "a platform service"
	case s.Source.Type == SourceDatabase:
		return "a database (its data directory is never mounted by another container)"
	case s.Source.Type == SourceWorker:
		return "a Worker (Workers keep no volumes)"
	case s.Kind == ServiceKindStatic:
		return "a static site (it runs no container)"
	case s.Source.Type != SourceImage && s.Source.Type != SourceGit:
		return "not an image or Git service"
	}
	return ""
}

// oneReplica is why s does not run exactly one fixed copy ("" when it does).
func oneReplica(s *Service) string {
	if s.Autoscale != nil {
		return "autoscales"
	}
	if s.Replicas > 1 { // 0 is a stored row before Defaults: one
		return fmt.Sprintf("runs %d replicas", s.Replicas)
	}
	return ""
}

func names(svcs []Service) string {
	out := make([]string, len(svcs))
	for i, s := range svcs {
		out[i] = s.Name
	}
	return strings.Join(out, ", ")
}

// CheckVolumeShares validates s, as it is about to be saved, against the other services of its
// project (project; an entry with s's id is ignored, so callers may pass the stored list). It
// covers both sides: the volumes s mounts from an owner, and, when s is an owner, what its
// followers need from it. An owner is looked up in project only, so an id of another project or
// organization is "not a service of this project", never a hint that it exists elsewhere.
func CheckVolumeShares(s *Service, project []Service) error {
	others := make([]Service, 0, len(project))
	for _, o := range project {
		if o.ID != s.ID || s.ID == "" {
			others = append(others, o)
		}
	}
	var followers []Service
	if s.ID != "" { // a service being created has none
		followers = VolumeFollowers(s.ID, others)
	}
	if len(followers) > 0 {
		if s.SharesVolumes() {
			return shareErr("%s shares its volumes with %s, so it cannot mount another service's volume", s.Name, names(followers))
		}
		if why := shareable(s); why != "" {
			return shareErr("%s shares its volumes with %s, so it must stay an image or Git service; it would be %s", s.Name, names(followers), why)
		}
		if why := oneReplica(s); why != "" {
			return shareErr("%s shares its volumes with %s, so it runs one replica on one node; it %s", s.Name, names(followers), why)
		}
		for _, f := range followers {
			for _, v := range f.Volumes {
				if v.FromService != s.ID {
					continue
				}
				own := slices.IndexFunc(s.Volumes, func(o Volume) bool { return o.FromService == "" && o.Name == v.Name })
				if own < 0 {
					return shareErr("volume %s is shared with %s; remove it from %s first", v.Name, f.Name, f.Name)
				}
				if s.DuckDB != nil && s.DuckDB.MountPath == s.Volumes[own].MountPath {
					return shareErr("volume %s holds %s's DuckDB database, which has one writer, so it cannot be shared with %s", v.Name, s.Name, f.Name)
				}
			}
		}
	}
	if !s.SharesVolumes() {
		return nil
	}
	ownerID := s.VolumeOwner()
	for _, v := range s.Volumes {
		if v.FromService == "" {
			continue
		}
		if v.FromService != ownerID {
			return shareErr("%s can mount the volumes of one other service; its volumes name %s and %s", s.Name, ownerID, v.FromService)
		}
		if v.SizeGB != 0 {
			return shareErr("volume %s is shared: its size threshold belongs to its owner", v.Name)
		}
		if s.DuckDB != nil && s.DuckDB.MountPath == v.MountPath {
			return shareErr("the DuckDB database of %s cannot be on volume %s, which another service owns", s.Name, v.Name)
		}
	}
	if s.ID != "" && ownerID == s.ID {
		return shareErr("%s cannot mount its own volume as a shared volume", s.Name)
	}
	if why := shareable(s); why != "" {
		return shareErr("only image and Git services can mount another service's volume; %s is %s", s.Name, why)
	}
	if why := oneReplica(s); why != "" {
		return shareErr("%s mounts a volume of another service, so it runs one replica on that service's node; it %s", s.Name, why)
	}
	i := slices.IndexFunc(others, func(o Service) bool { return o.ID == ownerID && !o.Deleting })
	if i < 0 || others[i].ProjectID != s.ProjectID {
		return shareErr("volumes: from_service %s is not a service of this project", ownerID)
	}
	owner := &others[i]
	if owner.SharesVolumes() {
		return shareErr("%s mounts volumes of another service, so its own volumes cannot be shared; share the volume of the service that owns it", owner.Name)
	}
	if why := shareable(owner); why != "" {
		return shareErr("only the volumes of image and Git services can be shared; %s is %s", owner.Name, why)
	}
	if why := oneReplica(owner); why != "" {
		return shareErr("%s would share its volumes, so it must run one replica on one node; it %s", owner.Name, why)
	}
	for _, v := range s.Volumes {
		if v.FromService == "" {
			continue
		}
		j := slices.IndexFunc(owner.Volumes, func(o Volume) bool { return o.FromService == "" && o.Name == v.Name })
		if j < 0 {
			return shareErr("%s has no volume named %s", owner.Name, v.Name)
		}
		if owner.DuckDB != nil && owner.DuckDB.MountPath == owner.Volumes[j].MountPath {
			return shareErr("volume %s holds %s's DuckDB database, which has one writer, so it cannot be shared", v.Name, owner.Name)
		}
	}
	return nil
}
