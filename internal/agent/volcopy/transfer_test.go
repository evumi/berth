package volcopy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

const testVolume = "berth-org_a-svc_test_env-env_b-data"

func tarData(t *testing.T, root string, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: root, Typeflag: tar.TypeDir, Mode: 0700, Uid: 999, Gid: 999}); err != nil {
		t.Fatal(err)
	}
	if data != nil {
		if err := tw.WriteHeader(&tar.Header{Name: root + "/secret", Typeflag: tar.TypeReg, Mode: 0600, Uid: 999, Gid: 999, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type fakeDocker struct {
	Docker
	volumes                                       map[string]volume.Volume
	source                                        []byte
	written                                       []byte
	calls                                         []string
	createOpts                                    client.ContainerCreateOptions
	copyOpts                                      client.CopyToContainerOptions
	busy                                          bool
	state                                         *container.State
	destination                                   []byte
	importJSON                                    string
	failHelper, failCopy, failRemove, failArchive bool
	creationRace                                  bool
	failVolumeCreate                              bool
	copyBlock                                     bool
}

func newFake(t *testing.T) *fakeDocker {
	return &fakeDocker{volumes: map[string]volume.Volume{}, source: tarData(t, "data", []byte("sensitive"))}
}
func (f *fakeDocker) ImageImport(ctx context.Context, src client.ImageImportSource, ref string, opts client.ImageImportOptions) (client.ImageImportResult, error) {
	f.calls = append(f.calls, "image-import")
	if ref != helperImage || src.SourceName != "-" {
		panic("wrong helper image")
	}
	tr := tar.NewReader(src.Source)
	if _, err := tr.Next(); err != io.EOF {
		panic("helper root is not empty")
	}
	body := f.importJSON
	if body == "" {
		body = `{"status":"sha256:1111111111111111111111111111111111111111111111111111111111111111"}`
	}
	return io.NopCloser(strings.NewReader(body)), nil
}
func (f *fakeDocker) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	var out client.ImageInspectResult
	if err := json.Unmarshal([]byte(`{"Id":"sha256:1111111111111111111111111111111111111111111111111111111111111111","Config":{"Labels":{"berth.system":"volume-helper","berth.volume-helper":"1"}}}`), &out); err != nil {
		panic(err)
	}
	return out, nil
}
func (f *fakeDocker) VolumeInspect(ctx context.Context, name string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	v, ok := f.volumes[name]
	if !ok {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	return client.VolumeInspectResult{Volume: v}, nil
}
func (f *fakeDocker) VolumeCreate(ctx context.Context, o client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	f.calls = append(f.calls, "volume-create")
	v := volume.Volume{Name: o.Name, Driver: o.Driver, Labels: o.Labels}
	if f.creationRace {
		v.Labels = map[string]string{ownerLabel: "somebody-else"}
	}
	f.volumes[o.Name] = v
	if f.failVolumeCreate {
		return client.VolumeCreateResult{}, context.Canceled
	}
	return client.VolumeCreateResult{Volume: v}, nil
}
func (f *fakeDocker) VolumeRemove(ctx context.Context, name string, o client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	f.calls = append(f.calls, "volume-remove")
	delete(f.volumes, name)
	return client.VolumeRemoveResult{}, nil
}
func (f *fakeDocker) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	if f.busy {
		return client.ContainerListResult{Items: []container.Summary{{ID: "busy"}}}, nil
	}
	return client.ContainerListResult{}, nil
}
func (f *fakeDocker) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: container.InspectResponse{State: f.state, Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: testVolume}}}}, nil
}
func (f *fakeDocker) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.createOpts = o
	f.calls = append(f.calls, "helper-create")
	if f.failHelper {
		return client.ContainerCreateResult{}, errors.New("daemon quoted secret")
	}
	return client.ContainerCreateResult{ID: "helper"}, nil
}
func (f *fakeDocker) ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.calls = append(f.calls, "helper-remove")
	if f.failRemove {
		return client.ContainerRemoveResult{}, errors.New("remove failed")
	}
	return client.ContainerRemoveResult{}, nil
}
func (f *fakeDocker) CopyFromContainer(ctx context.Context, id string, o client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	if o.SourcePath != "/data/." {
		panic("wrong source path")
	}
	if f.failArchive {
		return client.CopyFromContainerResult{}, errors.New("secret path")
	}
	data := f.source
	if !f.createOpts.HostConfig.Mounts[0].ReadOnly {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		tw.Close()
		data = b.Bytes()
		if f.destination != nil {
			data = f.destination
		}
	}
	return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(data))}, nil
}
func (f *fakeDocker) CopyToContainer(ctx context.Context, id string, o client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	f.copyOpts = o
	f.calls = append(f.calls, "copy")
	if f.failCopy {
		return client.CopyToContainerResult{}, errors.New("secret data echoed")
	}
	if f.copyBlock {
		<-ctx.Done()
		return client.CopyToContainerResult{}, ctx.Err()
	}
	var err error
	f.written, err = io.ReadAll(o.Content)
	return client.CopyToContainerResult{}, err
}

type sender struct {
	chunks []*agentpb.VolumeChunk
	size   int64
	badAck bool
	fail   bool
}

func (s *sender) Send(c *agentpb.VolumeChunk) error {
	if s.fail {
		return errors.New("send failed")
	}
	clone := &agentpb.VolumeChunk{TransferId: c.TransferId, Token: c.Token, Data: bytes.Clone(c.Data), Eof: c.Eof, Sha256: c.Sha256}
	s.chunks = append(s.chunks, clone)
	s.size += int64(len(c.Data))
	return nil
}
func (s *sender) CloseAndRecv() (*agentpb.VolumeSendAck, error) {
	n := s.size
	if s.badAck {
		n++
	}
	return &agentpb.VolumeSendAck{SizeBytes: n}, nil
}

type receiver struct {
	chunks []*agentpb.VolumeChunk
	ctx    context.Context
	block  bool
}

func (r *receiver) Recv() (*agentpb.VolumeChunk, error) {
	if len(r.chunks) == 0 {
		if r.block {
			<-r.ctx.Done()
			return nil, r.ctx.Err()
		}
		return nil, io.EOF
	}
	c := r.chunks[0]
	r.chunks = r.chunks[1:]
	return c, nil
}
func incoming(data []byte) []*agentpb.VolumeChunk {
	sum := sha256.Sum256(data)
	var chunks []*agentpb.VolumeChunk
	for len(data) > 0 {
		n := min(MaxChunk, len(data))
		chunks = append(chunks, &agentpb.VolumeChunk{Data: bytes.Clone(data[:n])})
		data = data[n:]
	}
	return append(chunks, &agentpb.VolumeChunk{Eof: true, Sha256: hex.EncodeToString(sum[:])})
}
func exportQ() *agentpb.ExportVolume {
	return &agentpb.ExportVolume{Volume: testVolume, TransferId: "transfer", Token: "token"}
}
func importQ() *agentpb.ImportVolume {
	return &agentpb.ImportVolume{Volume: testVolume, TransferId: "transfer", Token: "token", Labels: map[string]string{"berth.org": "org_a"}}
}

func TestExportImportRoundtrip(t *testing.T) {
	f := newFake(t)
	f.volumes[testVolume] = volume.Volume{Name: testVolume, Driver: "local"}
	r := &Runner{Docker: f}
	s := &sender{}
	exported, err := r.Export(context.Background(), exportQ(), func(context.Context) (Sender, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(s.chunks[0].Data) != 0 || s.chunks[0].Token != "token" || s.chunks[0].TransferId != "transfer" {
		t.Fatal("missing authorization preamble")
	}
	var data bytes.Buffer
	for _, c := range s.chunks[1:] {
		if len(c.Data) > MaxChunk {
			t.Fatal("oversized chunk")
		}
		data.Write(c.Data)
	}
	tr := tar.NewReader(bytes.NewReader(data.Bytes()))
	root, err := tr.Next()
	if err != nil || root.Name != "." || root.Mode != 0700 || root.Uid != 999 {
		t.Fatalf("root: %+v %v", root, err)
	}
	file, err := tr.Next()
	if err != nil || file.Name != "secret" || file.Mode != 0600 || file.Uid != 999 || file.Gid != 999 {
		t.Fatalf("file: %+v %v", file, err)
	}
	if !f.createOpts.HostConfig.Mounts[0].ReadOnly {
		t.Fatal("source helper is writable")
	}
	assertHelper(t, f.createOpts)
	if f.calls[len(f.calls)-1] != "helper-remove" {
		t.Fatal(f.calls)
	}
	target := newFake(t)
	rr := &Runner{Docker: target}
	imported, err := rr.Import(context.Background(), importQ(), func(context.Context) (Receiver, error) { return &receiver{chunks: s.chunks[1:]}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(exported, imported) {
		t.Fatalf("results differ: %v %v", exported, imported)
	}
	if !bytes.Equal(target.written, data.Bytes()) {
		t.Fatal("archive metadata or contents changed")
	}
	if target.copyOpts.DestinationPath != "/data" || !target.copyOpts.CopyUIDGID {
		t.Fatal("wrong extraction options")
	}
	if _, ok := target.volumes[testVolume]; !ok {
		t.Fatal("successful destination removed")
	}
	assertHelper(t, target.createOpts)
}
func assertHelper(t *testing.T, o client.ContainerCreateOptions) {
	t.Helper()
	h := o.HostConfig
	if o.Config.Image != "sha256:1111111111111111111111111111111111111111111111111111111111111111" || !o.Config.NetworkDisabled || h.Privileged || len(h.Binds) != 0 || !h.ReadonlyRootfs || len(h.Mounts) != 1 || h.Mounts[0].Type != mount.TypeVolume || !h.Mounts[0].VolumeOptions.NoCopy || h.NetworkMode != "none" {
		t.Fatalf("unsafe helper: %+v", o)
	}
}

func TestInvalidVolumeNames(t *testing.T) {
	for _, name := range []string{"", "berth-registry", "berth-buildkit-org_a", "../../volume", "-berth-org_a-svc_a-env_a-data", "berth-org_a-svc_a-env_a-/etc", "berth-org_a-svc_a-env_a-data socket", "berth-org_a-svc_a-env_a-"} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			q := exportQ()
			q.Volume = name
			_, err := (&Runner{Docker: f}).Export(context.Background(), q, nil)
			if err == nil || len(f.calls) != 0 {
				t.Fatalf("accepted %q", name)
			}
		})
	}
}

func TestExportRefusalsAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeDocker, *sender)
	}{
		{"absent", func(f *fakeDocker, s *sender) { delete(f.volumes, testVolume) }},
		{"in use", func(f *fakeDocker, s *sender) { f.busy = true }},
		{"driver options", func(f *fakeDocker, s *sender) {
			f.volumes[testVolume] = volume.Volume{Driver: "local", Options: map[string]string{"device": "/host"}}
		}},
		{"import progress error", func(f *fakeDocker, s *sender) { f.importJSON = `{"errorDetail":{"message":"sensitive"}}` }},
		{"malformed progress", func(f *fakeDocker, s *sender) { f.importJSON = `{"unfinished":` }},
		{"copy failure", func(f *fakeDocker, s *sender) { f.failArchive = true }},
		{"send failure", func(f *fakeDocker, s *sender) { s.fail = true }},
		{"wrong ack", func(f *fakeDocker, s *sender) { s.badAck = true }},
		{"remove failure", func(f *fakeDocker, s *sender) { f.failRemove = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.volumes[testVolume] = volume.Volume{Name: testVolume, Driver: "local"}
			s := &sender{}
			tc.setup(f, s)
			out, err := (&Runner{Docker: f}).Export(context.Background(), exportQ(), func(context.Context) (Sender, error) { return s, nil })
			if err == nil || out != nil {
				t.Fatalf("success: %v", out)
			}
			if strings.Contains(err.Error(), "sensitive") {
				t.Fatal("contents exposed")
			}
			for _, c := range f.calls {
				if c == "helper-create" && f.calls[len(f.calls)-1] != "helper-remove" {
					t.Fatal(f.calls)
				}
				if c == "volume-remove" {
					t.Fatal("source deleted")
				}
			}
		})
	}
}

func TestImportFailureCleanup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*fakeDocker, []*agentpb.VolumeChunk) []*agentpb.VolumeChunk
		retains bool
	}{
		{"checksum", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			c[len(c)-1].Sha256 = strings.Repeat("0", 64)
			return c
		}, false},
		{"missing EOF", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk { return c[:len(c)-1] }, false},
		{"oversized chunk", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			return []*agentpb.VolumeChunk{{Data: make([]byte, MaxChunk+1)}}
		}, false},
		{"data after EOF", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			return append(c, &agentpb.VolumeChunk{Data: []byte("extra")})
		}, false},
		{"bad transfer", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			c[0].TransferId = "other"
			return c
		}, false},
		{"bad tar", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			return incoming([]byte("not tar"))
		}, false},
		{"nonempty fresh destination", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			f.destination = tarData(t, "data", []byte("existing"))
			return c
		}, false},
		{"ambiguous volume create", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk {
			f.failVolumeCreate = true
			return c
		}, false},
		{"helper create", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk { f.failHelper = true; return c }, false},
		{"docker copy", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk { f.failCopy = true; return c }, false},
		{"helper removal", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk { f.failRemove = true; return c }, true},
		{"creation race", func(f *fakeDocker, c []*agentpb.VolumeChunk) []*agentpb.VolumeChunk { f.creationRace = true; return c }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			chunks := tc.setup(f, incoming(tarData(t, ".", []byte("sensitive"))))
			out, err := (&Runner{Docker: f}).Import(context.Background(), importQ(), func(context.Context) (Receiver, error) { return &receiver{chunks: chunks}, nil })
			if err == nil || out != nil {
				t.Fatalf("success: %v", out)
			}
			if strings.Contains(err.Error(), "sensitive") {
				t.Fatal("contents exposed")
			}
			_, exists := f.volumes[testVolume]
			if exists != tc.retains {
				t.Fatalf("target exists=%v calls=%v", exists, f.calls)
			}
			for i, c := range f.calls {
				if c == "volume-remove" && !f.failHelper && !f.failVolumeCreate && (i == 0 || f.calls[i-1] != "helper-remove") {
					t.Fatalf("removed before helper: %v", f.calls)
				}
			}
		})
	}
}
func TestImportPreexistingTargetUntouched(t *testing.T) {
	for _, empty := range []bool{true, false} {
		t.Run(map[bool]string{true: "empty", false: "populated"}[empty], func(t *testing.T) {
			f := newFake(t)
			f.volumes[testVolume] = volume.Volume{Name: testVolume, Driver: "local", Labels: map[string]string{"mine": "true"}}
			_, err := (&Runner{Docker: f}).Import(context.Background(), importQ(), nil)
			if err == nil {
				t.Fatal("existing volume accepted")
			}
			if _, ok := f.volumes[testVolume]; !ok {
				t.Fatal("existing volume removed")
			}
			for _, c := range f.calls {
				if c == "helper-create" || c == "copy" || c == "volume-remove" {
					t.Fatal(f.calls)
				}
			}
		})
	}
}
func TestImportCancellationStopsCopyAndCleans(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	f := newFake(t)
	f.copyBlock = true
	done := make(chan error, 1)
	go func() {
		_, err := (&Runner{Docker: f}).Import(ctx, importQ(), func(c context.Context) (Receiver, error) { return &receiver{ctx: c, block: true}, nil })
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled import succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("copy leaked after cancellation")
	}
	if _, ok := f.volumes[testVolume]; ok {
		t.Fatal("failed volume leaked")
	}
	if f.calls[len(f.calls)-2] != "helper-remove" || f.calls[len(f.calls)-1] != "volume-remove" {
		t.Fatal(f.calls)
	}
}

func TestArchiveRejectsEscapingPathsAndPreservesLinks(t *testing.T) {
	for _, name := range []string{"../outside", "/absolute", "data/../../outside", "data\\escape"} {
		var src, dst bytes.Buffer
		tw := tar.NewWriter(&src)
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Typeflag: tar.TypeReg})
		tw.Close()
		if err := copyArchive(&dst, &src, false); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	var src, dst bytes.Buffer
	tw := tar.NewWriter(&src)
	tw.WriteHeader(&tar.Header{Name: "data", Typeflag: tar.TypeDir, Mode: 0700})
	tw.WriteHeader(&tar.Header{Name: "data/link", Linkname: "data/secret", Typeflag: tar.TypeLink})
	tw.Close()
	if err := copyArchive(&dst, &src, true); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&dst)
	tr.Next()
	h, err := tr.Next()
	if err != nil || h.Name != "link" || h.Linkname != "secret" {
		t.Fatalf("link: %+v %v", h, err)
	}
}

func TestVolumeWriterStates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   *container.State
		blocked bool
	}{
		{"unknown", nil, true}, {"running", &container.State{Running: true}, true}, {"paused", &container.State{Paused: true}, true}, {"restarting", &container.State{Restarting: true}, true}, {"stopped", &container.State{Status: "exited"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.busy = true
			f.state = tc.state
			if blocked := (&Runner{Docker: f}).unused(context.Background(), testVolume) != nil; blocked != tc.blocked {
				t.Fatalf("blocked=%v want %v", blocked, tc.blocked)
			}
		})
	}
}

func TestVolumeChunksBounded(t *testing.T) {
	f := newFake(t)
	f.source = tarData(t, "data", bytes.Repeat([]byte{42}, MaxChunk*3+17))
	f.volumes[testVolume] = volume.Volume{Name: testVolume, Driver: "local"}
	s := &sender{}
	out, err := (&Runner{Docker: f}).Export(context.Background(), exportQ(), func(context.Context) (Sender, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	if out.SizeBytes < MaxChunk*3 {
		t.Fatal("stream truncated")
	}
	for _, c := range s.chunks {
		if len(c.Data) > MaxChunk {
			t.Fatal("oversized upload chunk")
		}
	}
}
