package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

// databaseFieldError maps a refused database change to a 422 on its field.
func databaseFieldError(err error) error {
	if fe, ok := errors.AsType[*databases.FieldError](err); ok {
		return invalid(fe.Field, fe.Message)
	}
	return err
}

type catalogEngine struct {
	Kind           string              `json:"kind"`
	Port           int                 `json:"port"`
	URLVariable    string              `json:"url_variable"`
	DefaultVersion string              `json:"default_version"`
	MemoryMB       int                 `json:"memory_mb"`
	Versions       []databases.Version `json:"versions"`
	// What the kind's members rely on; a custom image must keep these working.
	Features catalogFeatures `json:"features"`
}

type catalogFeatures struct {
	Replication bool   `json:"replication"`
	Proxy       string `json:"proxy,omitempty"` // pgbouncer | proxysql | haproxy
	Probe       string `json:"probe,omitempty"` // engine readiness probe; "" = HTTP or TCP
	ExternalTLS bool   `json:"external_tls"`
}

type catalogStorage struct {
	Driver      string `json:"driver"`
	Enforced    bool   `json:"enforced"`
	MinGB       int    `json:"min_gb"`
	MaxGB       int    `json:"max_gb"`
	WarnPercent int    `json:"warn_percent"`
}

// databaseCatalog lists the selectable engines and versions (GET /database-catalog).
func (s *server) databaseCatalog(w http.ResponseWriter, r *http.Request) {
	var out []catalogEngine
	for _, k := range databases.Kinds() {
		def, _ := databases.DefaultVersion(k.Name)
		probe, _ := databases.HealthProbe(&core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name}})
		f := catalogFeatures{Replication: databases.Clustered(k.Name), Probe: probe, ExternalTLS: databases.ExternalTLSPort(k.Name) > 0}
		if databases.UsesProxy(k.Name) {
			f.Proxy = map[string]string{"postgres": "pgbouncer", "mysql": "proxysql", "redis": "haproxy"}[k.Name]
		}
		out = append(out, catalogEngine{Kind: k.Name, Port: k.Port, URLVariable: k.URLKey, DefaultVersion: def.ID, MemoryMB: k.MemoryMB,
			Versions: databases.Versions(k.Name), Features: f})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"engines": out,
		"storage": catalogStorage{Driver: "local", Enforced: false, MinGB: databases.MinVolumeGB, MaxGB: databases.MaxVolumeGB, WarnPercent: databases.VolumeWarnPercent},
	})
}

type storageVolume struct {
	Member int    `json:"member"`
	Role   string `json:"role,omitempty"`
	NodeID string `json:"node_id"`
	Volume string `json:"volume"`
	// UsedBytes is Docker's figure; null when it could not be measured.
	UsedBytes  *int64     `json:"used_bytes"`
	MeasuredAt *time.Time `json:"measured_at,omitempty"`
	// State: ok | warning (>= warn_percent of size_gb) | over | unknown (not measured; no
	// threshold to compare with is "ok").
	State string `json:"state"`
}

type storageBackups struct {
	ScheduleHour      int        `json:"schedule_hour"` // -1: no daily backup
	TargetConfigured  bool       `json:"target_configured"`
	LastSucceededAt   *time.Time `json:"last_succeeded_at,omitempty"`
	LastSucceededSize int64      `json:"last_succeeded_size_bytes,omitempty"`
}

type storageView struct {
	ServiceID     string `json:"service_id"`
	EnvironmentID string `json:"environment_id"`
	// Persistent: the data directory is a named Docker volume kept across restarts and deploys.
	Persistent  bool            `json:"persistent"`
	Driver      string          `json:"driver"`
	Enforced    bool            `json:"enforced"`
	SizeGB      int             `json:"size_gb"`
	WarnPercent int             `json:"warn_percent"`
	MountPath   string          `json:"mount_path"`
	Volumes     []storageVolume `json:"volumes"`
	Backups     storageBackups  `json:"backups"`
}

const storageMeasureTimeout = 10 * time.Second

// getDatabaseStorage is GET /services/{service}/storage?environment=: where the data lives,
// the size threshold and the measured usage of every member's volume.
func (s *server) getDatabaseStorage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.databaseEnvironment(ctx, r, svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.databaseStorage(ctx, s.org(r), svc, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) databaseStorage(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (*storageView, error) {
	v := &storageView{ServiceID: svc.ID, EnvironmentID: envID, Persistent: true, Driver: "local", SizeGB: databases.DataVolumeSize(svc),
		WarnPercent: databases.VolumeWarnPercent, Volumes: []storageVolume{}, Backups: storageBackups{ScheduleHour: -1}}
	gen, _ := os.VolumeGeneration(ctx, svc.ID, envID)
	base := ""
	for _, vol := range svc.Volumes {
		if vol.Name == "data" {
			v.MountPath, base = vol.MountPath, deploy.DockerVolumeNameGen(os.OrgID(), svc.ID, envID, vol.Name, gen)
		}
	}
	if base != "" {
		members, err := os.DBMembers(ctx, svc.ID, envID)
		if err != nil {
			return nil, err
		}
		for _, m := range members {
			v.Volumes = append(v.Volumes, storageVolume{Member: m.Ordinal, Role: string(m.Role), NodeID: m.NodeID, Volume: databases.MemberVolume(base, m.Ordinal)})
		}
		if len(members) == 0 {
			node, err := os.VolumeNode(ctx, svc.ID, envID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return nil, err
			}
			if node != "" {
				v.Volumes = append(v.Volumes, storageVolume{NodeID: node, Volume: base})
			}
		}
	}
	slices.SortFunc(v.Volumes, func(a, b storageVolume) int { return a.Member - b.Member })
	s.measureVolumes(ctx, v)
	if sc, err := os.BackupScheduleOf(ctx, svc.ID); err == nil {
		v.Backups.ScheduleHour = sc.Hour
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if _, err := os.BackupTarget(ctx); err == nil {
		v.Backups.TargetConfigured = true
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	list, err := os.Backups(ctx, svc.ID, 50)
	if err != nil {
		return nil, err
	}
	for _, b := range list {
		if b.EnvironmentID == envID && b.Status == store.BackupSucceeded {
			at := b.At
			v.Backups.LastSucceededAt, v.Backups.LastSucceededSize = &at, b.SizeBytes
			break
		}
	}
	return v, nil
}

// measureVolumes asks each node for its volumes' sizes. A node that is offline or runs an
// agent without VolumeUsage leaves them unknown: usage is advisory.
func (s *server) measureVolumes(ctx context.Context, v *storageView) {
	byNode := map[string][]int{}
	for i := range v.Volumes {
		v.Volumes[i].State = "unknown"
		byNode[v.Volumes[i].NodeID] = append(byNode[v.Volumes[i].NodeID], i)
	}
	if s.d.DatabaseAgent == nil {
		return
	}
	// Nodes answer in parallel (a database has at most MaxMembers of them); each index of
	// v.Volumes belongs to exactly one node, so the goroutines never write the same entry.
	var wg sync.WaitGroup
	sem := make(chan struct{}, storageMeasureParallel)
	for node, idx := range byNode {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			names := make([]string, len(idx))
			for j, i := range idx {
				names[j] = v.Volumes[i].Volume
			}
			cctx, cancel := context.WithTimeout(ctx, storageMeasureTimeout)
			res, err := s.d.DatabaseAgent.Send(cctx, node, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_VolumeUsage{VolumeUsage: &agentpb.VolumeUsage{Volumes: names}}})
			cancel()
			if err != nil || !res.GetOk() || res.GetVolumeUsage() == nil {
				return
			}
			at := time.Unix(res.GetVolumeUsage().GetMeasuredAtUnix(), 0).UTC()
			for _, i := range idx {
				size, ok := res.GetVolumeUsage().GetSizeBytes()[v.Volumes[i].Volume]
				if !ok || size < 0 {
					continue
				}
				v.Volumes[i].UsedBytes, v.Volumes[i].MeasuredAt = &size, &at
				v.Volumes[i].State = usageState(size, v.SizeGB)
			}
		})
	}
	wg.Wait()
}

const storageMeasureParallel = 4

func usageState(used int64, sizeGB int) string {
	if sizeGB <= 0 {
		return "ok"
	}
	limit := int64(sizeGB) << 30
	switch {
	case used >= limit:
		return "over"
	case used*100 >= limit*databases.VolumeWarnPercent:
		return "warning"
	}
	return "ok"
}

// putDatabaseStorage is PUT /services/{service}/storage {size_gb}: raises the volume's size
// threshold. Nothing is resized on disk (Docker local volumes have no size), so no redeploy.
func (s *server) putDatabaseStorage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Org-scoped first: another org's service or environment is not found whatever the body says.
	cur, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.databaseEnvironment(ctx, r, cur)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var body struct {
		SizeGB *int `json:"size_gb"`
	}
	if err := decode(w, r, &body, 1024); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.SizeGB == nil {
		s.writeError(w, r, invalid("size_gb", "size_gb is required"))
		return
	}
	os := s.org(r)
	if cur.Platform != "" {
		s.writeError(w, r, invalid("size_gb", "platform databases manage their own storage"))
		return
	}
	if err := databases.ValidateVolumeSize(*body.SizeGB); err != nil || *body.SizeGB == 0 {
		s.writeError(w, r, invalid("size_gb", "size_gb must be between 1 and 16384"))
		return
	}
	next := *cur
	next.Volumes = slices.Clone(cur.Volumes)
	for i := range next.Volumes {
		if next.Volumes[i].Name == "data" {
			next.Volumes[i].SizeGB = *body.SizeGB
		}
	}
	if err := databases.CheckChange(cur, &next); err != nil {
		s.writeError(w, r, databaseFieldError(err))
		return
	}
	if *body.SizeGB != databases.DataVolumeSize(cur) { // the same size changes and audits nothing
		unlock := lockQuota(os.OrgID())
		if again, lerr := os.Service(ctx, cur.ID); lerr != nil {
			err = lerr
		} else if !slices.Equal(again.Volumes, cur.Volumes) {
			err = conflict("the service changed while this edit was prepared; reload it and try again")
		} else {
			again.Volumes = next.Volumes
			err = os.UpdateService(ctx, again)
		}
		unlock()
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.audit(r, os, "service.volume_size", "service:"+cur.ID, map[string]any{"from_gb": databases.DataVolumeSize(cur), "to_gb": *body.SizeGB})
	}
	v, err := s.databaseStorage(ctx, os, &next, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
