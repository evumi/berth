package panelmove

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

var errStore = errors.New("database is locked")

type flakyList struct {
	memList
	failRead bool
}

func (l *flakyList) AgentEndpoints(ctx context.Context) ([]string, error) {
	if l.failRead {
		return nil, errStore
	}
	return l.memList.AgentEndpoints(ctx)
}

func (l *flakyList) PanelBackends(ctx context.Context) ([]string, error) {
	if l.failRead {
		return nil, errStore
	}
	return l.memList.PanelBackends(ctx)
}

// A list that cannot be read may still name the target: the move must stay cancellable.
func TestCancelKeepsTheMoveWhenAListCannotBeRead(t *testing.T) {
	for _, which := range []string{"endpoints", "backends"} {
		t.Run(which, func(t *testing.T) {
			ctx := context.Background()
			eps := &flakyList{memList: memList{list: []string{"old.example.com:7001", "192.0.2.9:7001"}}, failRead: which == "endpoints"}
			backs := &flakyList{memList: memList{list: []string{"http://192.0.2.9:7000"}}, failRead: which == "backends"}
			m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: eps, Backends: backs,
				Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
			s := &State{ID: "pmv_1", TargetNodeID: "nod_1", GRPCEndpoint: "192.0.2.9:7001", HTTPBackend: "http://192.0.2.9:7000",
				Phase: PhasePrepared, SourceEpoch: 1, PreviousEndpoints: []string{"old.example.com:7001"}}
			if err := m.save(ctx, s); err != nil {
				t.Fatal(err)
			}
			if err := m.Cancel(ctx); !errors.Is(err, errStore) {
				t.Fatalf("cancel = %v, want the read error", err)
			}
			eps.failRead, backs.failRead = false, false
			if err := m.Cancel(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(eps.list, []string{"old.example.com:7001"}) || len(backs.list) != 0 {
				t.Fatalf("lists not restored: %v %v", eps.list, backs.list)
			}
		})
	}
}

// Completing is the only chance to retire the old panel's addresses, so a failure keeps the record.
func TestCompleteCanBeRetried(t *testing.T) {
	ctx := context.Background()
	eps := &flakyList{memList: memList{list: []string{"192.0.2.1:7443", "192.0.2.9:7001"}}, failRead: true}
	l := &flakyRetiring{flakyList: eps, failRetire: true}
	settings := memSettings{}
	m := New(Config{DataDir: t.TempDir(), Epoch: 2, GRPCPort: 7001, Settings: settings, Endpoints: l, Backends: eps})
	s := &State{ID: "pmv_1", GRPCEndpoint: "192.0.2.9:7001", Phase: PhasePromoted, SourceEpoch: 1, SourceHosts: []string{"192.0.2.1"}}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, fixed := range []*bool{&eps.failRead, &l.failRetire} {
		if err := m.Complete(ctx); !errors.Is(err, errStore) {
			t.Fatalf("complete = %v, want the store error", err)
		}
		*fixed = false
	}
	if err := m.Complete(ctx); err != nil {
		t.Fatal(err)
	}
	// Both the listed address and the one of the usual port, wherever it stopped before.
	if !slices.Equal(eps.list, []string{"192.0.2.9:7001"}) || !slices.Equal(l.retired, []string{"192.0.2.1:7443", "192.0.2.1:7001"}) || len(settings) != 0 {
		t.Fatalf("endpoints %v, retired %v, settings %v", eps.list, l.retired, settings)
	}
}

type flakyRetiring struct {
	*flakyList
	retired    []string
	failRetire bool
}

func (l *flakyRetiring) AgentRetiredEndpoints(context.Context) ([]string, error) {
	return slices.Clone(l.retired), nil
}

func (l *flakyRetiring) SetAgentRetiredEndpoints(_ context.Context, a []string) ([]string, error) {
	if l.failRetire {
		return nil, errStore
	}
	l.retired = slices.Clone(a)
	return a, nil
}
