package compose

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Encrypter stores variable values (*secrets.Box satisfies it).
type Encrypter interface {
	EncryptVariable(ctx context.Context, v *core.Variable, value []byte) error
}

// FileEncrypter stores config file content (*secrets.Box satisfies it). A plan with files
// needs an Encrypter that also implements it.
type FileEncrypter interface {
	EncryptServiceFile(ctx context.Context, f *core.ServiceFile, content []byte) error
}

// Importer creates the services of a plan.
type Importer struct {
	Secrets Encrypter
	// Validate normalizes and checks one service exactly like the service API does (it may
	// rewrite fields). Required.
	Validate func(*core.Service) error
	Now      func() time.Time
}

func (im *Importer) now() time.Time {
	if im.Now != nil {
		return im.Now().UTC()
	}
	return time.Now().UTC()
}

// Check validates every planned service in place (Validate), sets the project, and fails if
// a name is already taken in the project. Problems are collected into one *Error.
func (im *Importer) Check(ctx context.Context, os store.OrgStore, projectID string, plan *Plan) error {
	existing, err := os.Services(ctx, projectID)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, s := range existing {
		taken[s.Slug] = true
	}
	var probs []Problem
	for _, p := range plan.Services {
		p.Service.ProjectID, p.Service.OrgID = projectID, os.OrgID()
		if taken[p.Service.Slug] {
			probs = append(probs, Problem{Service: p.ComposeName, Message: fmt.Sprintf("a service named %s already exists in the project", p.Service.Slug)})
			continue
		}
		if err := im.Validate(&p.Service); err != nil {
			probs = append(probs, Problem{Service: p.ComposeName, Message: validationMessage(err)})
		}
	}
	if len(probs) > 0 {
		return &Error{probs}
	}
	return nil
}

// validationMessage is the validator's message; Validate must return user-safe errors.
func validationMessage(err error) string { return err.Error() }

// Apply creates the planned services (already Checked) and stores their variables in the
// project's production environment, inside st's transaction. It returns the created services
// in plan order.
func (im *Importer) Apply(ctx context.Context, st store.Store, orgID, projectID, by string, plan *Plan) ([]core.Service, error) {
	var out []core.Service
	err := st.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(orgID)
		var prod *core.Environment
		envs, err := os.Environments(ctx, projectID)
		if err != nil {
			return err
		}
		for i := range envs {
			if envs[i].Kind == core.EnvProduction {
				prod = &envs[i]
			}
		}
		if prod == nil {
			return fmt.Errorf("project %s has no production environment: %w", projectID, core.ErrNotFound)
		}
		out = out[:0]
		for _, p := range plan.Services {
			svc := p.Service
			svc.ID, svc.OrgID, svc.ProjectID, svc.CreatedAt = "", orgID, projectID, im.now()
			if err := os.CreateService(ctx, &svc); err != nil {
				return fmt.Errorf("service %s: %w", svc.Name, err)
			}
			for _, k := range p.Variables {
				v := &core.Variable{ID: ids.New(ids.Variable), OrgID: orgID, ProjectID: projectID, EnvironmentID: prod.ID, ServiceID: svc.ID, Key: k,
					UpdatedBy: by, UpdatedAt: im.now()}
				if err := im.Secrets.EncryptVariable(ctx, v, []byte(p.values[k])); err != nil {
					return err
				}
				if err := os.SetVariable(ctx, v); err != nil {
					return err
				}
			}
			for _, pf := range p.Files {
				fe, ok := im.Secrets.(FileEncrypter)
				if !ok {
					return fmt.Errorf("service %s: config files cannot be encrypted by this panel", svc.Name)
				}
				content, _ := p.FileContent(pf.Path)
				f := &core.ServiceFile{ID: ids.New(ids.ServiceFile), OrgID: orgID, ProjectID: projectID, EnvironmentID: prod.ID, ServiceID: svc.ID,
					Path: pf.Path, Mode: pf.Mode, UID: pf.UID, GID: pf.GID, UpdatedBy: by, UpdatedAt: im.now()}
				if err := fe.EncryptServiceFile(ctx, f, []byte(content)); err != nil {
					return err
				}
				if err := os.SetServiceFile(ctx, f); err != nil {
					return fmt.Errorf("service %s: config file %s: %w", svc.Name, pf.Path, err)
				}
			}
			p.Service.ID = svc.ID
			out = append(out, svc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
