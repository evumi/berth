package memstore

import (
	"context"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

type gitTables struct {
	conns map[string]*core.GitConnection
	hooks map[[2]string]map[int64]*core.GitRepoHook // [org, connection] -> repo -> hook
}

func (t *gitTables) init() {
	if t.conns == nil {
		t.conns, t.hooks = map[string]*core.GitConnection{}, map[[2]string]map[int64]*core.GitRepoHook{}
	}
}

func (o *orgStore) CreateGitConnection(ctx context.Context, c *core.GitConnection) error {
	defer o.lock()()
	o.s.git.init()
	if c.ID == "" {
		c.ID = ids.New(ids.GitConnection)
	}
	if c.Status == "" {
		c.Status = "ok"
	}
	if len(c.TokenCipher) == 0 || len(c.WebhookCipher) == 0 {
		return core.ErrInvalid
	}
	c.OrgID = o.org
	o.s.git.conns[c.ID] = cp(c)
	return nil
}

func (o *orgStore) gitConn(id string) (*core.GitConnection, error) {
	o.s.git.init()
	if c, ok := o.s.git.conns[id]; ok && c.OrgID == o.org {
		return c, nil
	}
	return nil, notFound("git connection", id)
}

func (o *orgStore) GitConnection(ctx context.Context, id string) (*core.GitConnection, error) {
	defer o.lock()()
	c, err := o.gitConn(id)
	if err != nil {
		return nil, err
	}
	return cp(c), nil
}

func (o *orgStore) GitConnections(ctx context.Context) ([]core.GitConnection, error) {
	defer o.lock()()
	o.s.git.init()
	var out []core.GitConnection
	for _, c := range o.s.git.conns {
		if c.OrgID == o.org {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *orgStore) UpdateGitConnection(ctx context.Context, c *core.GitConnection) error {
	defer o.lock()()
	cur, err := o.gitConn(c.ID)
	if err != nil {
		return err
	}
	if len(c.TokenCipher) == 0 {
		return core.ErrInvalid
	}
	cur.Name, cur.Account, cur.TokenLast4, cur.TokenExpiresAt = c.Name, c.Account, c.TokenLast4, c.TokenExpiresAt
	cur.Status, cur.Problem, cur.TokenCipher, cur.TokenNonce = c.Status, c.Problem, c.TokenCipher, c.TokenNonce
	return nil
}

func (o *orgStore) DeleteGitConnection(ctx context.Context, id string) error {
	defer o.lock()()
	if _, err := o.gitConn(id); err != nil {
		return err
	}
	for _, sv := range o.s.services {
		if sv.OrgID == o.org && sv.Source.GitConnectionID == id {
			sv.Source.GitConnectionID, sv.Source.GitRepoID = "", 0
		}
	}
	delete(o.s.git.conns, id)
	delete(o.s.git.hooks, [2]string{o.org, id})
	return nil
}

func (o *orgStore) PutGitRepoHook(ctx context.Context, h *core.GitRepoHook) error {
	defer o.lock()()
	if _, err := o.gitConn(h.ConnectionID); err != nil {
		return err
	}
	h.OrgID = o.org
	k := [2]string{o.org, h.ConnectionID}
	if o.s.git.hooks[k] == nil {
		o.s.git.hooks[k] = map[int64]*core.GitRepoHook{}
	}
	o.s.git.hooks[k][h.RepoID] = cp(h)
	return nil
}

func (o *orgStore) GitRepoHook(ctx context.Context, connectionID string, repoID int64) (*core.GitRepoHook, error) {
	defer o.lock()()
	o.s.git.init()
	if h, ok := o.s.git.hooks[[2]string{o.org, connectionID}][repoID]; ok {
		return cp(h), nil
	}
	return nil, notFound("git repository hook", connectionID)
}

func (o *orgStore) GitRepoHooks(ctx context.Context, connectionID string) ([]core.GitRepoHook, error) {
	defer o.lock()()
	o.s.git.init()
	var out []core.GitRepoHook
	for _, h := range o.s.git.hooks[[2]string{o.org, connectionID}] {
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RepoID < out[j].RepoID })
	return out, nil
}

func (o *orgStore) DeleteGitRepoHook(ctx context.Context, connectionID string, repoID int64) error {
	defer o.lock()()
	o.s.git.init()
	m := o.s.git.hooks[[2]string{o.org, connectionID}]
	if _, ok := m[repoID]; !ok {
		return notFound("git repository hook", connectionID)
	}
	delete(m, repoID)
	return nil
}

func (o *orgStore) ServicesByConnection(ctx context.Context, connectionID string) ([]core.Service, error) {
	defer o.lock()()
	var out []core.Service
	for _, sv := range o.s.services {
		if sv.OrgID == o.org && connectionID != "" && sv.Source.GitConnectionID == connectionID {
			out = append(out, *cpService(sv))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) GitConnectionOrg(ctx context.Context, id string) (string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.git.init()
	if c, ok := s.git.conns[id]; ok {
		return c.OrgID, nil
	}
	return "", notFound("git connection", id)
}

func (o *orgStore) SetGitConnectionStatus(ctx context.Context, id, status, problem string) error {
	defer o.lock()()
	c, err := o.gitConn(id)
	if err != nil {
		return err
	}
	c.Status, c.Problem = status, problem
	return nil
}

func (o *orgStore) SetGitConnectionTokenInfo(ctx context.Context, id, account string, expiresAt time.Time) error {
	defer o.lock()()
	c, err := o.gitConn(id)
	if err != nil {
		return err
	}
	c.Account, c.TokenExpiresAt = account, expiresAt
	return nil
}

func (o *orgStore) SetGitConnectionReminder(ctx context.Context, id string, stage int) error {
	defer o.lock()()
	c, err := o.gitConn(id)
	if err != nil {
		return err
	}
	c.TokenReminder = stage
	return nil
}

func (o *orgStore) SetGitConnectionName(ctx context.Context, id, name string) error {
	defer o.lock()()
	c, err := o.gitConn(id)
	if err != nil {
		return err
	}
	c.Name = name
	return nil
}
