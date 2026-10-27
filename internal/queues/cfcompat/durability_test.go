package cfcompat

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/queues"
)

type unconfirmedExec struct{ calls int }

func (x *unconfirmedExec) Exec(context.Context, ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	x.calls++
	return []*agentpb.ValkeyReply{
		{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("msg_stored")}, {IsInt: true}}},
		{IsArray: true, Array: []*agentpb.ValkeyReply{{IsInt: true, Int: 0}, {IsInt: true, Int: 0}}},
	}, nil
}

func TestDurabilityUnknownDisablesSDKRetry(t *testing.T) {
	ex := &unconfirmedExec{}
	q := &Queue{Def: queues.Def{Name: "jobs", Env: "e"}, Exec: ex, Key: []byte("0123456789abcdef0123456789abcdef"),
		AAD: func(id string) queues.AAD { return queues.AAD{Env: "e", Queue: "jobs", ID: id} }}
	h := &Handler{Resolver: &fakeResolver{q: q, perms: []Perm{PermSend}}}
	code, answer, headers := call(t, h, http.MethodPost, Prefix+"/accounts/a/queues/jobs/messages", "Bearer good", `{"body":"value","dedup_id":"same-id"}`)
	if code != 503 || answer.Success || len(answer.Errors) != 1 || answer.Errors[0].Code != CodeInternal ||
		!strings.Contains(answer.Errors[0].Message, "durability_unknown") || headers.Get("X-Should-Retry") != "false" || ex.calls != 1 {
		t.Fatalf("code=%d answer=%+v headers=%v calls=%d", code, answer, headers, ex.calls)
	}
}
