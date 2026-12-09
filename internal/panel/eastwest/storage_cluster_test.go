package eastwest

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A storage cluster member is its own service, so peers dial its slug alias on the S3 port and on
// the Raft port. Only a service that carries the cluster command publishes the second one east-west.
func TestComputeStorageClusterExtraPorts(t *testing.T) {
	const h = core.InstanceHealthy
	member := func(id, slug string) core.Service {
		s := svc(id, "org1", "prj1", slug, 9000)
		s.Platform = core.PlatformStorage
		s.Command = []string{"sh", "-c", "script", core.StorageClusterArg}
		return s
	}
	m := func(id, svcID, node, s3, raft string) core.Instance {
		i := inst(id, "org1", svcID, "production", node, s3, h, 100)
		i.ExtraBackends = map[int]string{core.StorageRaftPort: raft}
		return i
	}
	in := Input{
		Instances: []core.Instance{
			m("i1", "s1", "A", "10.0.0.1:40000", "10.0.0.1:40001"),
			m("i2", "s2", "B", "10.0.0.2:40000", "10.0.0.2:40001"),
			m("i3", "s3", "C", "10.0.0.3:40000", "10.0.0.3:40001"),
		},
		Services: map[string]core.Service{"s1": member("s1", "berth-s3-aaaa"), "s2": member("s2", "berth-s3-bbbb"), "s3": member("s3", "berth-s3-cccc")},
		Nodes:    []string{"A", "B", "C"},
	}
	got := render(Compute(in), "A", "B", "C")
	want := "A: production[org1/prj1]{berth-s3-bbbb:9000=10.0.0.2:40000+9001=10.0.0.2:40001 berth-s3-cccc:9000=10.0.0.3:40000+9001=10.0.0.3:40001}\n" +
		"B: production[org1/prj1]{berth-s3-aaaa:9000=10.0.0.1:40000+9001=10.0.0.1:40001 berth-s3-cccc:9000=10.0.0.3:40000+9001=10.0.0.3:40001}\n" +
		"C: production[org1/prj1]{berth-s3-aaaa:9000=10.0.0.1:40000+9001=10.0.0.1:40001 berth-s3-bbbb:9000=10.0.0.2:40000+9001=10.0.0.2:40001}\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	// A single-node storage service, a standby and any other service keep the old behaviour: a slug
	// alias carries the service port only, even if a stray extra address was recorded.
	for name, mutate := range map[string]func(*core.Service){
		"standby command": func(s *core.Service) { s.Command = []string{"sh", "-c", "script"} },
		"not storage":     func(s *core.Service) { s.Platform = "" },
		"wrong argument":  func(s *core.Service) { s.Command[3] = "other" },
	} {
		s := member("s2", "berth-s3-bbbb")
		mutate(&s)
		in2 := in
		in2.Services = map[string]core.Service{"s1": member("s1", "berth-s3-aaaa"), "s2": s}
		in2.Instances = in.Instances[:2]
		in2.Nodes = []string{"A"}
		got := render(Compute(in2), "A")
		if want := "A: production[org1/prj1]{berth-s3-bbbb:9000=10.0.0.2:40000}\n"; got != want {
			t.Errorf("%s: got %s want %s", name, got, want)
		}
	}
}

// An ordinary service's declared extra ports (compose `expose`) are forwarded across nodes on its
// slug alias; a published address the service does not declare (a public TCP port) is not.
func TestComputeServiceExtraPorts(t *testing.T) {
	const h = core.InstanceHealthy
	s := svc("s1", "org1", "prj1", "db", 8123)
	s.ExtraPorts = []int{9000}
	i := inst("i1", "org1", "s1", "production", "B", "10.0.0.2:40000", h, 100)
	i.ExtraBackends = map[int]string{9000: "10.0.0.2:40001", 5432: "10.0.0.2:40002"}
	other := svc("s2", "org1", "prj1", "web", 80)
	w := inst("i2", "org1", "s2", "production", "A", "10.0.0.1:40000", h, 100)
	in := Input{
		Instances: []core.Instance{i, w},
		Services:  map[string]core.Service{"s1": s, "s2": other},
		Nodes:     []string{"A"},
	}
	got := render(Compute(in), "A")
	if want := "A: production[org1/prj1]{db:8123=10.0.0.2:40000+9000=10.0.0.2:40001}\n"; got != want {
		t.Errorf("got %s want %s", got, want)
	}
}
