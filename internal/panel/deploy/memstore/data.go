package memstore

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// P2 tables, mirroring store/sqlite/data.go.
type dataTables struct {
	targets        map[string]*store.BackupTarget          // org -> target
	backupKeys     map[string][]store.OrgBackupKey         // org -> keys
	backupSettings map[string]*store.ServiceBackupSettings // service -> settings
	backupRestores map[string]*store.BackupRestore
	backups        map[string]*store.Backup
	schedules      map[string]*store.BackupSchedule       // service -> schedule
	links          map[[2]string]*store.ServiceLink       // (database, service)
	deps           map[[2]string]*store.ServiceDependency // (source, target)
	previewDB      map[string]*store.PreviewDatabase      // service id
	sharedDB       map[string]*store.SharedDatabase       // service id
	foreignRedis   map[string]map[int]string              // database id -> index -> project
	channels       map[string][]store.NotificationChannel
	langs          map[string]string
	messages       map[[3]string]store.NotificationMessage // (org, channel, ref)
}

// tables must be called with the lock held.
func (s *Store) tables() *dataTables {
	if s.data == nil {
		s.data = &dataTables{
			targets: map[string]*store.BackupTarget{}, backupKeys: map[string][]store.OrgBackupKey{},
			backupSettings: map[string]*store.ServiceBackupSettings{}, backupRestores: map[string]*store.BackupRestore{},
			backups:   map[string]*store.Backup{},
			schedules: map[string]*store.BackupSchedule{}, links: map[[2]string]*store.ServiceLink{},
			deps:      map[[2]string]*store.ServiceDependency{},
			previewDB: map[string]*store.PreviewDatabase{}, sharedDB: map[string]*store.SharedDatabase{}, foreignRedis: map[string]map[int]string{},
			channels: map[string][]store.NotificationChannel{}, langs: map[string]string{},
			messages: map[[3]string]store.NotificationMessage{},
		}
	}
	return s.data
}

// svc must be called with the lock held.
func (o *orgStore) svc(id string) (*core.Service, error) {
	if sv, ok := o.s.services[id]; ok && sv.OrgID == o.org {
		return sv, nil
	}
	return nil, notFound("service", id)
}

func (o *orgStore) BackupTarget(ctx context.Context) (*store.BackupTarget, error) {
	defer o.lock()()
	if t, ok := o.s.tables().targets[o.org]; ok {
		return cp(t), nil
	}
	return nil, notFound("backup target", o.org)
}

func (o *orgStore) PutBackupTarget(ctx context.Context, t *store.BackupTarget) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if t.Endpoint == "" || t.Bucket == "" || len(t.SecretCipher) == 0 {
		return fmt.Errorf("backup target: %w", core.ErrInvalid)
	}
	t.OrgID = o.org
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = time.Now().UTC()
	}
	o.s.tables().targets[o.org] = cp(t)
	return nil
}

func (o *orgStore) DeleteBackupTarget(ctx context.Context) error {
	defer o.lock()()
	d := o.s.tables()
	if _, ok := d.targets[o.org]; !ok {
		return notFound("backup target", o.org)
	}
	delete(d.targets, o.org)
	return nil
}

func (o *orgStore) CreateBackup(ctx context.Context, b *store.Backup) error {
	defer o.lock()()
	sv, err := o.svc(b.ServiceID)
	if err != nil {
		return err
	}
	if b.EnvironmentID != "" {
		e, ok := o.s.envs[b.EnvironmentID]
		if !ok || e.OrgID != o.org || e.ProjectID != sv.ProjectID {
			return notFound("environment", b.EnvironmentID)
		}
	}
	if b.ID == "" {
		b.ID = ids.New("bak")
	}
	if b.At.IsZero() {
		b.At = time.Now().UTC()
	}
	if b.Status == "" {
		b.Status = store.BackupRunning
	}
	if b.BackupType == "" {
		b.BackupType = store.BackupTypeLogical
	}
	b.OrgID = o.org
	o.s.tables().backups[b.ID] = cp(b)
	return nil
}

func (o *orgStore) UpdateBackup(ctx context.Context, b *store.Backup) error {
	defer o.lock()()
	x, ok := o.s.tables().backups[b.ID]
	if !ok || x.OrgID != o.org {
		return notFound("backup", b.ID)
	}
	x.Status, x.ObjectKey, x.SizeBytes, x.Encryption, x.KeyVersion, x.SHA256, x.ManifestJSON, x.Error, x.FinishedAt =
		b.Status, b.ObjectKey, b.SizeBytes, b.Encryption, b.KeyVersion, b.SHA256, b.ManifestJSON, b.Error, b.FinishedAt
	return nil
}

func (o *orgStore) Backup(ctx context.Context, id string) (*store.Backup, error) {
	defer o.lock()()
	if x, ok := o.s.tables().backups[id]; ok && x.OrgID == o.org {
		return cp(x), nil
	}
	return nil, notFound("backup", id)
}

func (o *orgStore) Backups(ctx context.Context, serviceID string, limit int) ([]store.Backup, error) {
	defer o.lock()()
	var out []store.Backup
	for _, b := range o.s.tables().backups {
		if b.OrgID == o.org && b.ServiceID == serviceID {
			out = append(out, *b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) SetBackupSchedule(ctx context.Context, serviceID string, hour int) error {
	return o.PutBackupSchedule(ctx, serviceID, hour, "")
}

func (o *orgStore) PutBackupSchedule(ctx context.Context, serviceID string, hour int, spec string) error {
	defer o.lock()()
	if hour < -1 || hour > 23 || len(spec) > 4096 {
		return fmt.Errorf("backup schedule: %w", core.ErrInvalid)
	}
	if _, err := o.svc(serviceID); err != nil {
		return err
	}
	o.s.tables().schedules[serviceID] = &store.BackupSchedule{OrgID: o.org, ServiceID: serviceID, Hour: hour, Spec: spec}
	return nil
}

func (o *orgStore) BackupScheduleOf(ctx context.Context, serviceID string) (*store.BackupSchedule, error) {
	defer o.lock()()
	if x, ok := o.s.tables().schedules[serviceID]; ok && x.OrgID == o.org {
		if _, err := o.svc(serviceID); err == nil {
			return cp(x), nil
		}
	}
	return nil, notFound("backup schedule", serviceID)
}

func (y *system) BackupSchedules(ctx context.Context) ([]store.BackupSchedule, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BackupSchedule
	for id, x := range s.tables().schedules {
		if sv, ok := s.services[id]; ok && sv.OrgID == x.OrgID && x.Hour >= 0 {
			out = append(out, *x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OrgID+out[i].ServiceID < out[j].OrgID+out[j].ServiceID })
	return out, nil
}

func (y *system) BackupsRunning(ctx context.Context) ([]store.Backup, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Backup
	for _, b := range s.tables().backups {
		if b.Status == store.BackupRunning {
			out = append(out, *b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *orgStore) AddServiceLink(ctx context.Context, l *store.ServiceLink) (bool, error) {
	defer o.lock()()
	if l.DatabaseID == "" || l.ServiceID == "" || l.DatabaseID == l.ServiceID {
		return false, fmt.Errorf("service link: %w", core.ErrInvalid)
	}
	db, err := o.svc(l.DatabaseID)
	if err != nil {
		return false, err
	}
	sv, err := o.svc(l.ServiceID)
	if err != nil {
		return false, err
	}
	if db.ProjectID != sv.ProjectID {
		if sh, ok := o.s.tables().sharedDB[db.ID]; !ok || sh.OrgID != o.org {
			return false, notFound("service", l.ServiceID)
		}
	}
	k := [2]string{l.DatabaseID, l.ServiceID}
	d := o.s.tables()
	if _, ok := d.links[k]; ok {
		return false, nil
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}
	l.OrgID = o.org
	d.links[k] = cp(l)
	if _, recorded := d.foreignRedis[db.ID][l.RedisDB]; recorded || l.RedisDB > 0 && db.ProjectID != sv.ProjectID {
		if d.foreignRedis[db.ID] == nil {
			d.foreignRedis[db.ID] = map[int]string{}
		}
		d.foreignRedis[db.ID][l.RedisDB] = sv.ProjectID
	}
	return true, nil
}

func (o *orgStore) CopyForeignRedisIndexes(_ context.Context, fromID, toID string) error {
	defer o.lock()()
	for _, id := range []string{fromID, toID} {
		if _, err := o.svc(id); err != nil {
			return err
		}
	}
	d := o.s.tables()
	if from := d.foreignRedis[fromID]; len(from) > 0 {
		d.foreignRedis[toID] = maps.Clone(from)
	}
	return nil
}

func (o *orgStore) ForeignRedisIndexes(_ context.Context, databaseID string) (map[int]string, error) {
	defer o.lock()()
	if _, err := o.svc(databaseID); err != nil {
		return map[int]string{}, nil
	}
	out := map[int]string{}
	maps.Copy(out, o.s.tables().foreignRedis[databaseID])
	return out, nil
}

func (o *orgStore) ServiceLinks(ctx context.Context, databaseID string) ([]store.ServiceLink, error) {
	defer o.lock()()
	var out []store.ServiceLink
	for k, l := range o.s.tables().links {
		if l.OrgID != o.org || k[0] != databaseID {
			continue
		}
		// Rows of deleted services disappear like the SQL cascade.
		if _, err := o.svc(k[0]); err != nil {
			continue
		}
		if _, err := o.svc(k[1]); err != nil {
			continue
		}
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServiceID < out[j].ServiceID })
	return out, nil
}

func (o *orgStore) DeleteServiceLink(ctx context.Context, databaseID, serviceID string) error {
	defer o.lock()()
	k := [2]string{databaseID, serviceID}
	d := o.s.tables()
	if l, ok := d.links[k]; !ok || l.OrgID != o.org {
		return notFound("service link", serviceID)
	}
	delete(d.links, k)
	return nil
}

func (o *orgStore) AddServiceDependency(ctx context.Context, dep *store.ServiceDependency) (bool, error) {
	defer o.lock()()
	if dep.SourceServiceID == "" || dep.TargetServiceID == "" || dep.SourceServiceID == dep.TargetServiceID {
		return false, fmt.Errorf("service dependency: %w", core.ErrInvalid)
	}
	src, err := o.svc(dep.SourceServiceID)
	if err != nil {
		return false, err
	}
	dst, err := o.svc(dep.TargetServiceID)
	if err != nil {
		return false, err
	}
	if src.ProjectID != dst.ProjectID || (dep.ProjectID != "" && dep.ProjectID != src.ProjectID) {
		return false, notFound("service", dep.TargetServiceID)
	}
	k := [2]string{dep.SourceServiceID, dep.TargetServiceID}
	d := o.s.tables()
	if cur, ok := d.deps[k]; ok && cur.OrgID == o.org {
		if dep.EnvKey != "" {
			cur.EnvKey = dep.EnvKey
		} else {
			dep.EnvKey = cur.EnvKey
		}
		dep.OrgID = cur.OrgID
		dep.ProjectID = cur.ProjectID
		dep.CreatedBy = cur.CreatedBy
		dep.CreatedAt = cur.CreatedAt
		return false, nil
	}
	if dep.CreatedAt.IsZero() {
		dep.CreatedAt = time.Now().UTC()
	}
	dep.OrgID = o.org
	dep.ProjectID = src.ProjectID
	d.deps[k] = cp(dep)
	return true, nil
}

func (o *orgStore) ServiceDependencies(ctx context.Context, projectID string) ([]store.ServiceDependency, error) {
	defer o.lock()()
	var out []store.ServiceDependency
	for k, dep := range o.s.tables().deps {
		if dep.OrgID != o.org || dep.ProjectID != projectID {
			continue
		}
		if _, err := o.svc(k[0]); err != nil {
			continue
		}
		if _, err := o.svc(k[1]); err != nil {
			continue
		}
		out = append(out, *dep)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].SourceServiceID != out[j].SourceServiceID {
			return out[i].SourceServiceID < out[j].SourceServiceID
		}
		return out[i].TargetServiceID < out[j].TargetServiceID
	})
	return out, nil
}

func (o *orgStore) DeleteServiceDependency(ctx context.Context, projectID, sourceServiceID, targetServiceID string) error {
	defer o.lock()()
	k := [2]string{sourceServiceID, targetServiceID}
	d := o.s.tables()
	if dep, ok := d.deps[k]; !ok || dep.OrgID != o.org || dep.ProjectID != projectID {
		return notFound("service dependency", targetServiceID)
	}
	delete(d.deps, k)
	return nil
}

func (o *orgStore) PreviewDatabase(ctx context.Context, serviceID string) (*store.PreviewDatabase, error) {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return nil, err
	}
	if p, ok := o.s.tables().previewDB[serviceID]; ok && p.OrgID == o.org {
		return cp(p), nil
	}
	return nil, notFound("preview database", serviceID)
}

func (o *orgStore) PreviewDatabases(ctx context.Context, projectID string) ([]store.PreviewDatabase, error) {
	defer o.lock()()
	var out []store.PreviewDatabase
	for id, p := range o.s.tables().previewDB {
		if _, err := o.svc(id); err != nil || p.OrgID != o.org || p.ProjectID != projectID {
			continue
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayPort < out[j].GatewayPort })
	return out, nil
}

func (o *orgStore) SetPreviewDatabase(ctx context.Context, p *store.PreviewDatabase) error {
	if p.Mode != store.PreviewDatabaseShared && p.Mode != store.PreviewDatabaseEnvironment {
		return core.ErrInvalid
	}
	defer o.lock()()
	sv, err := o.svc(p.ServiceID)
	if err != nil {
		return err
	}
	if sv.Source.Type != core.SourceDatabase || sv.Platform != "" {
		return core.ErrInvalid
	}
	d := o.s.tables()
	if cur, ok := d.previewDB[p.ServiceID]; ok {
		p.GatewayPort = cur.GatewayPort
	} else if p.GatewayPort == 0 {
		taken := map[int]bool{}
		for _, a := range p.Avoid {
			taken[a] = true
		}
		for id, u := range d.previewDB {
			if _, err := o.svc(id); err == nil && u.OrgID == o.org && u.ProjectID == sv.ProjectID {
				taken[u.GatewayPort] = true
			}
		}
		for port := store.PreviewGatewayPortFirst; port < store.PreviewGatewayPortFirst+store.PreviewGatewayPorts; port++ {
			if !taken[port] {
				p.GatewayPort = port
				break
			}
		}
		if p.GatewayPort == 0 {
			return core.ErrConflict
		}
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	p.OrgID, p.ProjectID = o.org, sv.ProjectID
	d.previewDB[p.ServiceID] = cp(p)
	return nil
}

func (o *orgStore) SharedDatabase(ctx context.Context, serviceID string) (*store.SharedDatabase, error) {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return nil, err
	}
	if d, ok := o.s.tables().sharedDB[serviceID]; ok && d.OrgID == o.org {
		return cp(d), nil
	}
	return nil, notFound("shared database", serviceID)
}

func (o *orgStore) SharedDatabases(ctx context.Context) ([]store.SharedDatabase, error) {
	defer o.lock()()
	var out []store.SharedDatabase
	for id, d := range o.s.tables().sharedDB {
		if _, err := o.svc(id); err != nil || d.OrgID != o.org {
			continue
		}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayPort < out[j].GatewayPort })
	return out, nil
}

func (o *orgStore) ShareDatabase(ctx context.Context, d *store.SharedDatabase) error {
	defer o.lock()()
	sv, err := o.svc(d.ServiceID)
	if err != nil {
		return err
	}
	if sv.Source.Type != core.SourceDatabase || sv.Platform != "" {
		return core.ErrInvalid
	}
	t := o.s.tables()
	if cur, ok := t.sharedDB[d.ServiceID]; ok {
		*d = *cp(cur)
		return nil
	}
	taken := map[int]bool{}
	for _, a := range d.Avoid {
		taken[a] = true
	}
	for id, u := range t.sharedDB {
		if _, err := o.svc(id); err == nil && u.OrgID == o.org {
			taken[u.GatewayPort] = true
		}
	}
	d.GatewayPort = 0
	for port := store.PreviewGatewayPortFirst; port < store.PreviewGatewayPortFirst+store.PreviewGatewayPorts; port++ {
		if !taken[port] {
			d.GatewayPort = port
			break
		}
	}
	if d.GatewayPort == 0 {
		return core.ErrConflict
	}
	if d.SharedAt.IsZero() {
		d.SharedAt = time.Now().UTC()
	}
	d.OrgID, d.ProjectID = o.org, sv.ProjectID
	t.sharedDB[d.ServiceID] = cp(d)
	return nil
}

func (o *orgStore) UnshareDatabase(ctx context.Context, serviceID string) error {
	defer o.lock()()
	t := o.s.tables()
	d, ok := t.sharedDB[serviceID]
	if !ok || d.OrgID != o.org {
		return notFound("shared database", serviceID)
	}
	for k, l := range t.links {
		if l.OrgID != o.org || k[0] != serviceID {
			continue
		}
		if c, err := o.svc(k[1]); err == nil && c.ProjectID != d.ProjectID {
			return core.ErrConflict
		}
	}
	delete(t.sharedDB, serviceID)
	return nil
}

func (o *orgStore) ProjectSharedLinks(ctx context.Context, projectID string) ([]store.ServiceLink, error) {
	defer o.lock()()
	t := o.s.tables()
	var out []store.ServiceLink
	for k, l := range t.links {
		if l.OrgID != o.org {
			continue
		}
		d, ok := t.sharedDB[k[0]]
		if !ok || d.OrgID != o.org || d.ProjectID == projectID {
			continue
		}
		if _, err := o.svc(k[0]); err != nil {
			continue
		}
		if c, err := o.svc(k[1]); err != nil || c.ProjectID != projectID {
			continue
		}
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DatabaseID+out[i].ServiceID < out[j].DatabaseID+out[j].ServiceID })
	return out, nil
}

func (o *orgStore) NotificationChannels(ctx context.Context) ([]store.NotificationChannel, error) {
	defer o.lock()()
	src := o.s.tables().channels[o.org]
	out := make([]store.NotificationChannel, len(src))
	for i, c := range src {
		c.Events = append([]string(nil), c.Events...)
		c.ProjectIDs = append([]string(nil), c.ProjectIDs...)
		out[i] = c
	}
	return out, nil
}

func (o *orgStore) ReplaceNotificationChannels(ctx context.Context, chans []store.NotificationChannel) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	d := o.s.tables()
	for org, list := range d.channels {
		if org == o.org {
			continue
		}
		for _, c := range list {
			for _, n := range chans {
				if n.ID != "" && n.ID == c.ID {
					return fmt.Errorf("notification channel: %w", core.ErrConflict)
				}
			}
		}
	}
	out := make([]store.NotificationChannel, len(chans))
	now := time.Now().UTC()
	for i := range chans {
		c := &chans[i]
		if c.ID == "" {
			c.ID = ids.New("ntf")
		}
		if c.CreatedAt.IsZero() {
			c.CreatedAt = now
		}
		if c.UpdatedAt.IsZero() {
			c.UpdatedAt = now
		}
		if c.Events == nil {
			c.Events = []string{}
		}
		if c.ProjectIDs == nil {
			c.ProjectIDs = []string{}
		}
		if c.Format == "" {
			c.Format = "text"
		}
		c.OrgID = o.org
		out[i] = *c
		out[i].Events = append([]string(nil), c.Events...)
		out[i].ProjectIDs = append([]string(nil), c.ProjectIDs...)
	}
	d.channels[o.org] = out
	return nil
}

func (o *orgStore) NotifyLanguage(ctx context.Context) (string, error) {
	defer o.lock()()
	if l, ok := o.s.tables().langs[o.org]; ok {
		return l, nil
	}
	return "zh", nil
}

func (o *orgStore) SetNotifyLanguage(ctx context.Context, lang string) error {
	defer o.lock()()
	if lang != "zh" && lang != "en" {
		return fmt.Errorf("language: %w", core.ErrInvalid)
	}
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	o.s.tables().langs[o.org] = lang
	return nil
}

func (o *orgStore) NotificationMessage(ctx context.Context, channelID, ref string) (*store.NotificationMessage, error) {
	defer o.lock()()
	m, ok := o.s.tables().messages[[3]string{o.org, channelID, ref}]
	if !ok || time.Since(m.UpdatedAt) > 30*24*time.Hour {
		return nil, notFound("notification message", ref)
	}
	return &m, nil
}

func (o *orgStore) PutNotificationMessage(ctx context.Context, m *store.NotificationMessage) error {
	defer o.lock()()
	if m.ChannelID == "" || m.Ref == "" || m.ChatID == "" || m.MessageID <= 0 {
		return fmt.Errorf("notification message: %w", core.ErrInvalid)
	}
	d := o.s.tables()
	found := false
	for _, c := range d.channels[o.org] {
		found = found || c.ID == m.ChannelID
	}
	if !found {
		return notFound("notification channel", m.ChannelID)
	}
	now := time.Now().UTC()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	m.OrgID, m.UpdatedAt = o.org, now
	d.messages[[3]string{o.org, m.ChannelID, m.Ref}] = *m
	return nil
}
