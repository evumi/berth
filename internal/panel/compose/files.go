package compose

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/evumi/berth/internal/core"
)

// PlannedFile describes a config file the import stores for a service. Content is never part
// of the JSON; Planned.FileContent returns it for Apply.
type PlannedFile struct {
	Path   string `json:"path"`
	Mode   int    `json:"mode"`
	UID    int    `json:"uid"`
	GID    int    `json:"gid"`
	Size   int    `json:"size"`

	content string
}

// FileContent returns the content of the planned file at path (callers encrypt it at once).
func (p *Planned) FileContent(path string) (string, bool) {
	for i := range p.Files {
		if p.Files[i].Path == path {
			return p.Files[i].content, true
		}
	}
	return "", false
}

// mapConfigs turns a service's configs references into planned files. Only the inline
// "content:" form is supported: Berth has no host files to read, no external objects and no
// import-time environment to read from, so every other source is refused by name.
func mapConfigs(sc types.ServiceConfig, project *types.Project, svc *core.Service, fail func(string)) []PlannedFile {
	var out []PlannedFile
	var set []core.ServiceFile
	for _, ref := range sc.Configs {
		def, ok := project.Configs[ref.Source]
		if !ok {
			fail(fmt.Sprintf("config %q is not defined in the top-level configs", ref.Source))
			continue
		}
		switch {
		case bool(def.External):
			fail(fmt.Sprintf("config %q is external; Berth cannot read it: give the file inline with content:", ref.Source))
			continue
		case def.File != "":
			fail(fmt.Sprintf("config %q uses file:, but Berth has no host files to read: give the file inline with content:", ref.Source))
			continue
		case def.Environment != "":
			fail(fmt.Sprintf("config %q uses environment:, which Berth does not read: give the file inline with content:", ref.Source))
			continue
		}
		target := ref.Target
		if target == "" {
			target = "/" + ref.Source
		} else if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		mode := core.DefaultServiceFileMode
		if ref.Mode != nil {
			mode = int(*ref.Mode)
		}
		uid, gid, bad := 0, 0, false
		for _, o := range []struct {
			s string
			d *int
		}{{ref.UID, &uid}, {ref.GID, &gid}} {
			if o.s == "" {
				continue
			}
			n, err := strconv.Atoi(o.s)
			if err != nil || n < 0 {
				fail(fmt.Sprintf("config %q: uid and gid must be numbers", ref.Source))
				bad = true
				break
			}
			*o.d = n
		}
		if bad {
			continue
		}
		if err := core.ValidateServiceFile(target, mode, uid, gid, len(def.Content)); err != nil {
			fail(fmt.Sprintf("config %q at %s: %v", ref.Source, strconv.Quote(target), err))
			continue
		}
		for _, v := range svc.Volumes {
			if target == v.MountPath || strings.HasPrefix(target, v.MountPath+"/") {
				fail(fmt.Sprintf("config %q at %s is under the volume mounted at %s, which would hide it", ref.Source, target, v.MountPath))
				bad = true
				break
			}
		}
		if bad {
			continue
		}
		out = append(out, PlannedFile{Path: target, Mode: mode, UID: uid, GID: gid, Size: len(def.Content), content: def.Content})
		set = append(set, core.ServiceFile{Path: target, Size: len(def.Content)})
	}
	if err := core.ValidateServiceFileSet(set); err != nil {
		fail(err.Error())
		return nil
	}
	return out
}
