//go:build docker

package capabilities_test

// Queues and alarms end to end with the real binaries, in the same kind of rig as
// TestValkeyDind but its own dind container (berthtest-queues-dind) and panel ports
// (127.0.0.1:28100, gRPC :28101). Two apps from the Valkey image: a consumer (busybox nc runs a
// small handler that stores every request and answers with the status in /tmp/status) and a
// producer that calls the node-local API with raw HTTP over nc.
//
// Checked: a push delivery with a valid Berth-Signature; a failing consumer retried, then
// dead-lettered, then replayed from the panel; alarms set, moved, deleted and fired; a pull
// queue; a preview's queues of the same name kept apart from production's; deliveries going
// on while the panel is stopped.

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/signing"
)

const consumerScript = `mkdir -p /tmp/reqs; echo 200 > /tmp/status
cat > /tmp/h.sh <<'EOF'
#!/bin/sh
read -r line
path=$(printf %s "$line" | cut -d' ' -f2)
len=0
f=/tmp/reqs/$(cat /proc/sys/kernel/random/uuid)
: > "$f.part"
while IFS= read -r h; do
  h=$(printf %s "$h" | tr -d '\r')
  [ -z "$h" ] && break
  printf '%s\n' "$h" >> "$f.part"
  case "$h" in [Cc]ontent-[Ll]ength:*) len=$(printf %s "${h#*:}" | tr -d ' ');; esac
done
head -c "$len" > "$f.b"
code=200
case "$path" in
  /jobs*|/alarm*) code=$(cat /tmp/status); printf 'Path: %s\nAt: %s\n' "$path" "$(date +%s)" >> "$f.part"; mv "$f.part" "$f.h";;
  *) rm -f "$f.part" "$f.b";;
esac
printf 'HTTP/1.1 %s X\r\nContent-Length: 0\r\nConnection: close\r\n\r\n' "$code"
EOF
chmod +x /tmp/h.sh
exec nc -lk -p 8080 -e /tmp/h.sh`

type req struct {
	path   string
	header map[string]string
	body   []byte
}

// requests reads what the consumer stored, oldest first.
func (r *rig) requests(ctr string) []req {
	r.t.Helper()
	out := r.must(30*time.Second, "docker", "exec", ctr, "sh", "-c",
		`for f in $(ls -tr /tmp/reqs/*.h 2>/dev/null); do echo '==='; cat "$f"; echo '---'; base64 "${f%.h}.b" | tr -d '\n'; echo; done`)
	var reqs []req
	for _, part := range strings.Split(out, "===\n")[1:] {
		head, b64, _ := strings.Cut(part, "---\n")
		body, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		q := req{header: map[string]string{}, body: body}
		for _, l := range strings.Split(strings.TrimSpace(head), "\n") {
			k, v, _ := strings.Cut(l, ": ")
			q.header[strings.ToLower(k)] = v
		}
		q.path = q.header["path"]
		reqs = append(reqs, q)
	}
	return reqs
}

func (r *rig) waitRequests(ctr string, n int, what string) []req {
	r.t.Helper()
	for i := 0; ; i++ {
		if got := r.requests(ctr); len(got) >= n {
			return got
		}
		if i > 300 {
			r.t.Fatalf("waiting for %s: the consumer got %d requests, want %d", what, len(r.requests(ctr)), n)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// appCall sends one request from an app container to its node-local API (raw HTTP over nc).
func (r *rig) appCall(ctr, method, path, body string) (int, string) {
	r.t.Helper()
	u, err := url.Parse(r.envOf(ctr, "BERTH_CONFIG_URL"))
	if err != nil || u.Port() != "7300" {
		r.t.Fatalf("BERTH_CONFIG_URL %v", u)
	}
	tok := r.envOf(ctr, "BERTH_CONFIG_TOKEN")
	raw := method + " " + path + " HTTP/1.1\r\nHost: " + u.Host + "\r\nAuthorization: Bearer " + tok +
		"\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + body
	out, _ := r.exec(30*time.Second, []string{"REQ=" + raw}, "docker", "exec", "-e", "REQ", ctr, "sh", "-c",
		`printf '%s' "$REQ" | nc -w 10 `+u.Hostname()+` `+u.Port())
	status, rest, _ := strings.Cut(out, "\r\n")
	f := strings.Fields(status)
	if len(f) < 2 {
		r.t.Fatalf("%s %s: no answer: %q", method, path, out)
	}
	code, _ := strconv.Atoi(f[1])
	_, b, _ := strings.Cut(rest, "\r\n\r\n")
	return code, b
}

func (r *rig) svc(org, project, name string, port int, command []string) string {
	var s struct{ ID string }
	body := map[string]any{"name": name, "source": map[string]any{"type": "image", "image": appImage}, "command": command}
	if port > 0 {
		body["port"] = port
	}
	r.api.do("POST", "/orgs/"+org+"/projects/"+project+"/services", body, &s)
	return s.ID
}

type batchBody struct {
	Queue    string `json:"queue"`
	Messages []struct {
		ID          string          `json:"id"`
		Body        json.RawMessage `json:"body"`
		Attempts    int             `json:"attempts"`
		ContentType string          `json:"contentType"`
	} `json:"messages"`
}

func TestQueuesDind(t *testing.T) {
	r := newRigOn(t, "berthtest-queues-dind", "127.0.0.1:28100", "28101")
	var s struct {
		Org struct{ ID string } `json:"org"`
	}
	r.api.do("POST", "/setup", map[string]string{"email": "owner@example.com", "password": "correct horse battery", "name": "Owner", "org_name": "Alpha"}, &s)
	org := s.Org.ID
	r.joinAgent()
	panel0 := r.pidRSS(r.panel.Process.Pid)

	pa, prod := r.project(org, "shop")
	db, err := sqlite.Open(filepath.Join(r.dataDir, "panel", "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := "/orgs/" + org + "/projects/" + pa
	for _, c := range []string{"queues", "alarms"} {
		r.api.do("PUT", base+"/capabilities/"+c, map[string]any{"enabled": true}, nil)
	}
	r.waitValkey(org, pa, "ready")
	consumer := r.svc(org, pa, "consumer", 8080, []string{"sh", "-c", consumerScript})
	producer := r.svc(org, pa, "producer", 0, []string{"sleep", "100000"}) // no port: nothing to probe
	qBase := base + "/environments/" + prod + "/queues"
	r.api.do("POST", qBase, map[string]any{"name": "emails", "consumer_service_id": consumer, "path": "/jobs/email", "max_batch_timeout": 0, "max_attempts": 2}, nil)
	r.api.do("POST", qBase, map[string]any{"name": "work", "mode": "pull"}, nil)
	r.api.do("PUT", base+"/environments/"+prod+"/alarms/target", map[string]any{"consumer_service_id": consumer, "path": "/alarm"}, nil)
	r.waitLive(org, r.deploy(org, consumer, prod))
	r.waitLive(org, r.deploy(org, producer, prod))
	ctrC := r.container("label=berth.env="+prod, "label=berth.service="+consumer)
	ctrP := r.container("label=berth.env="+prod, "label=berth.service="+producer)
	secret := r.envOf(ctrC, "BERTH_SIGNING_SECRET")
	if len(secret) != 64 || r.envOf(ctrP, "BERTH_SIGNING_SECRET") != secret {
		t.Fatalf("BERTH_SIGNING_SECRET %q", secret)
	}
	verify := func(q req) {
		t.Helper()
		if err := signing.Verify([]byte(secret), q.header["berth-signature"], q.body, time.Now(), 0); err != nil {
			t.Fatalf("signature of %s: %v (%s)", q.path, err, q.header["berth-signature"])
		}
	}

	// 1. Sent from the producer through BERTH_CONFIG_URL, delivered to the consumer, signed.
	start := time.Now()
	if code, b := r.appCall(ctrP, "POST", "/v1/queues/emails/messages", `{"body":{"to":"a@example.com"}}`); code != 201 {
		t.Fatalf("send: %d %s", code, b)
	}
	got := r.waitRequests(ctrC, 1, "the first delivery")
	t.Logf("delivered %v after the send", time.Since(start).Round(10*time.Millisecond))
	verify(got[0])
	var bb batchBody
	_ = json.Unmarshal(got[0].body, &bb)
	if got[0].path != "/jobs/email" || got[0].header["berth-source"] != "queue" || got[0].header["berth-queue"] != "emails" ||
		bb.Queue != "emails" || len(bb.Messages) != 1 || string(bb.Messages[0].Body) != `{"to":"a@example.com"}` || bb.Messages[0].Attempts != 1 {
		t.Fatalf("delivery %+v %s", got[0].header, got[0].body)
	}
	t.Log("push: delivered as a batch with a valid Berth-Signature")

	// 2. The consumer fails: retried after 10 s, then (max_attempts 2) dead-lettered; replay.
	r.must(10*time.Second, "docker", "exec", ctrC, "sh", "-c", "echo 500 > /tmp/status")
	r.appCall(ctrP, "POST", "/v1/queues/emails/messages", `{"body":"x","content_type":"text"}`)
	got = r.waitRequests(ctrC, 3, "the retry")
	t.Logf("retried after %s s", strconv.Itoa(atoi(got[2].header["at"])-atoi(got[1].header["at"])))
	if atoi(got[2].header["at"])-atoi(got[1].header["at"]) < 9 {
		t.Fatalf("retried too early: %v / %v", got[1].header["at"], got[2].header["at"])
	}
	var dlq struct {
		Items []capabilities.DeadView `json:"items"`
	}
	for i := 0; ; i++ {
		r.api.do("GET", qBase+"/emails/dlq", nil, &dlq)
		if len(dlq.Items) == 1 {
			break
		}
		if i > 100 {
			t.Fatalf("no dead letter: %+v", dlq)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if dlq.Items[0].LastStatus != 500 || dlq.Items[0].Attempts != 2 || dlq.Items[0].Reason != "max_attempts" {
		t.Fatalf("dead letter %+v", dlq.Items[0])
	}
	var msg capabilities.MessageView
	r.api.do("GET", qBase+"/emails/messages/"+dlq.Items[0].ID, nil, &msg)
	if string(msg.Body) != `"x"` || msg.ContentType != "text" || msg.State != "dead" {
		t.Fatalf("dead message %+v", msg)
	}
	r.must(10*time.Second, "docker", "exec", ctrC, "sh", "-c", "echo 200 > /tmp/status")
	var rep struct{ Replayed int }
	r.api.do("POST", qBase+"/emails/dlq/replay", map[string]any{"all": true}, &rep)
	got = r.waitRequests(ctrC, 4, "the replayed message")
	verify(got[3])
	if rep.Replayed != 1 || !strings.Contains(string(got[3].body), `"body":"x"`) {
		t.Fatalf("replay %+v %s", rep, got[3].body)
	}
	var deliveries struct {
		Items []map[string]any `json:"items"`
	}
	r.api.do("GET", qBase+"/emails/deliveries", nil, &deliveries)
	t.Logf("non-2xx retried, then the DLQ, replay delivered; %d delivery records", len(deliveries.Items))

	// 3. Alarms: set, move, delete; the moved one fires once with its new data.
	n := len(got)
	at := func(d time.Duration) string { return strconv.FormatInt(time.Now().Add(d).UnixMilli(), 10) }
	if code, b := r.appCall(ctrP, "PUT", "/v1/alarms/user-42", `{"scheduled_time":`+at(time.Hour)+`,"data":{"v":1}}`); code != 200 {
		t.Fatalf("set alarm: %d %s", code, b)
	}
	if code, b := r.appCall(ctrP, "PUT", "/v1/alarms/user-42", `{"scheduled_time":`+at(3*time.Second)+`,"data":{"v":2}}`); code != 200 || !strings.Contains(b, `"replaced":true`) {
		t.Fatalf("move alarm: %d %s", code, b)
	}
	r.appCall(ctrP, "PUT", "/v1/alarms/gone", `{"scheduled_time":`+at(2*time.Second)+`}`)
	if code, _ := r.appCall(ctrP, "DELETE", "/v1/alarms/gone", ``); code != 204 {
		t.Fatalf("delete alarm: %d", code)
	}
	r.appCall(ctrP, "PUT", "/v1/alarms/cancelled", `{"scheduled_time":`+at(2*time.Second)+`}`)
	r.api.do("DELETE", base+"/environments/"+prod+"/alarms/cancelled", nil, nil)
	got = r.waitRequests(ctrC, n+1, "the alarm")
	time.Sleep(4 * time.Second) // the deleted and cancelled ones would have fired by now
	got = r.requests(ctrC)
	if len(got) != n+1 {
		t.Fatalf("%d requests after the alarms, want %d", len(got), n+1)
	}
	al := got[n]
	verify(al)
	var info struct {
		Key        string          `json:"key"`
		Data       json.RawMessage `json:"data"`
		RetryCount int             `json:"retryCount"`
	}
	_ = json.Unmarshal(al.body, &info)
	if al.path != "/alarm" || al.header["berth-source"] != "alarm" || info.Key != "user-42" || string(info.Data) != `{"v":2}` || info.RetryCount != 0 {
		t.Fatalf("alarm %+v %s", al.header, al.body)
	}
	if code, _ := r.appCall(ctrP, "GET", "/v1/alarms/user-42", ``); code != 404 {
		t.Fatalf("a fired alarm is still pending: %d", code)
	}
	t.Log("alarms: overwrite moves it, delete and the panel's cancel stop it, the alarm target gets it signed")

	// 4. Pull.
	r.appCall(ctrP, "POST", "/v1/queues/work/messages/batch", `{"messages":[{"body":1},{"body":2}]}`)
	code, b := r.appCall(ctrP, "POST", "/v1/queues/work/messages/pull", `{"batch_size":10,"visibility_timeout_ms":60000}`)
	var pulled struct {
		Messages []struct {
			LeaseID string `json:"lease_id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal([]byte(b), &pulled)
	if code != 200 || len(pulled.Messages) != 2 {
		t.Fatalf("pull: %d %s", code, b)
	}
	if code, b := r.appCall(ctrP, "POST", "/v1/queues/work/messages/ack", `{"acks":[{"lease_id":"`+pulled.Messages[0].LeaseID+`"},{"lease_id":"`+pulled.Messages[1].LeaseID+`"}]}`); code != 200 || !strings.Contains(b, `"acked":2`) {
		t.Fatalf("ack: %d %s", code, b)
	}
	t.Log("pull: batch, pull, ack")

	// 5. A preview: same queue names, its own data; its consumer gets only its messages.
	prev := &core.Environment{ProjectID: pa, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, Status: core.EnvActive}
	if err := db.Org(org).CreateEnvironment(r.ctx, prev); err != nil {
		t.Fatal(err)
	}
	pBase := base + "/environments/" + prev.ID + "/queues"
	r.api.do("POST", pBase, map[string]any{"name": "emails", "consumer_service_id": consumer, "path": "/jobs/email", "max_batch_timeout": 0}, nil)
	r.api.do("POST", pBase, map[string]any{"name": "work", "mode": "pull"}, nil)
	r.waitLive(org, r.deploy(org, consumer, prev.ID))
	r.waitLive(org, r.deploy(org, producer, prev.ID))
	ctrCP := r.container("label=berth.env="+prev.ID, "label=berth.service="+consumer)
	ctrPP := r.container("label=berth.env="+prev.ID, "label=berth.service="+producer)
	if r.envOf(ctrCP, "BERTH_SIGNING_SECRET") == secret {
		t.Fatal("the preview has production's signing secret")
	}
	r.appCall(ctrP, "POST", "/v1/queues/work/messages", `{"body":"prod only"}`)
	if code, b := r.appCall(ctrPP, "POST", "/v1/queues/work/messages/pull", `{}`); code != 200 || strings.Contains(b, "prod only") {
		t.Fatalf("the preview pulled production's message: %d %s", code, b)
	}
	before := len(r.requests(ctrC))
	r.appCall(ctrPP, "POST", "/v1/queues/emails/messages", `{"body":"from the preview"}`)
	pgot := r.waitRequests(ctrCP, 1, "the preview's delivery")
	if !strings.Contains(string(pgot[0].body), "from the preview") {
		t.Fatalf("preview delivery %s", pgot[0].body)
	}
	time.Sleep(2 * time.Second)
	if len(r.requests(ctrC)) != before {
		t.Fatal("production's consumer got the preview's message")
	}
	if code, _ := r.appCall(ctrPP, "POST", "/v1/queues/nope/messages", `{"body":1}`); code != 404 {
		t.Fatalf("unknown queue in the preview: %d", code)
	}
	t.Log("preview: shadow queues of the same names, delivered to the preview's own consumer only")

	panel1 := r.pidRSS(r.panel.Process.Pid)

	// 6. The panel stops: sending and delivering go on from the agent's cache.
	_ = r.panel.Process.Signal(syscall.SIGTERM)
	_ = r.panel.Wait()
	n = len(r.requests(ctrC))
	if code, b := r.appCall(ctrP, "POST", "/v1/queues/emails/messages", `{"body":"panel down"}`); code != 201 {
		t.Fatalf("send with the panel down: %d %s", code, b)
	}
	got = r.waitRequests(ctrC, n+1, "a delivery with the panel down")
	verify(got[n])
	if !strings.Contains(string(got[n].body), "panel down") {
		t.Fatalf("delivery %s", got[n].body)
	}
	t.Log("panel stopped: send and delivery go on")
	vk := r.container("label=berth.platform=valkey")
	t.Logf("memory: panel RSS %d KiB before queues, %d KiB after the run; valkey RSS %d KiB; agent RSS %s",
		panel0, panel1, r.containerRSS(vk), strings.TrimSpace(r.must(10*time.Second, "sh", "-c", "grep VmRSS /proc/$(pidof berth-agent)/status")))
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}
