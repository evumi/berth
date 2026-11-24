package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/queues"
)

// Queues manages queues and alarms (*capabilities.Manager; docs/API.md "Queue management").
// Nil: those routes answer 503.
type Queues interface {
	QueuesIn(ctx context.Context, orgID, projectID, envID, region string) ([]capabilities.QueueView, error)
	QueueIn(ctx context.Context, orgID, projectID, envID, name, region string) (*capabilities.QueueView, error)
	CreateQueue(ctx context.Context, orgID, projectID, envID string, in capabilities.QueueInput, by string) (*capabilities.QueueView, error)
	UpdateQueue(ctx context.Context, orgID, projectID, envID, name string, in capabilities.QueueInput) (*capabilities.QueueView, []string, error)
	DeleteQueue(ctx context.Context, orgID, projectID, envID, name string) error
	SendMessageIn(ctx context.Context, orgID, projectID, envID, name, region string, in queues.MessageInput) (*capabilities.SendResult, error)
	MessageIn(ctx context.Context, orgID, projectID, envID, name, id, region string) (*capabilities.MessageView, error)
	DeliveriesIn(ctx context.Context, orgID, projectID, envID, name, region string, limit int) ([]queues.Delivery, error)
	DeadLettersIn(ctx context.Context, orgID, projectID, envID, name, region, cursor string, limit int) ([]capabilities.DeadView, string, error)
	ReplayIn(ctx context.Context, orgID, projectID, envID, name, region string, ids []string, all bool) (int, error)
	PurgeIn(ctx context.Context, orgID, projectID, envID, name, region string, ids []string, all bool) (int, error)
	Alarms(ctx context.Context, orgID, projectID, envID, cursor string, limit int) (*capabilities.AlarmsView, error)
	SetAlarmTarget(ctx context.Context, orgID, projectID, envID string, in capabilities.AlarmTargetInput, by string) (*capabilities.AlarmsView, error)
	DeleteAlarmTarget(ctx context.Context, orgID, projectID, envID string) error
	CancelAlarm(ctx context.Context, orgID, projectID, envID, key string) error
}

func (s *server) queueRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	q := "/projects/{project}/environments/{env}/queues"
	r.Get(q, s.listQueues)
	r.With(member).Post(q, s.createQueue)
	r.Get(q+"/{name}", s.getQueue)
	r.With(member).Patch(q+"/{name}", s.patchQueue)
	r.With(member).Delete(q+"/{name}", s.deleteQueue)
	r.With(member).Post(q+"/{name}/messages", s.sendQueueMessage)
	r.With(member).Get(q+"/{name}/messages/{id}", s.getQueueMessage)
	r.Get(q+"/{name}/deliveries", s.queueDeliveries)
	r.Get(q+"/{name}/dlq", s.queueDLQ)
	r.With(member).Post(q+"/{name}/dlq/replay", s.queueDLQAction(true))
	r.With(member).Post(q+"/{name}/dlq/purge", s.queueDLQAction(false))

	a := "/projects/{project}/environments/{env}/alarms"
	r.Get(a, s.listAlarms)
	r.With(member).Put(a+"/target", s.putAlarmTarget)
	r.With(member).Delete(a+"/target", s.deleteAlarmTarget)
	r.Get(a+"/deliveries", s.alarmDeliveries)
	r.Get(a+"/dead", s.alarmDead)
	r.With(member).Get(a+"/messages/{id}", s.getAlarmMessage)
	r.With(member).Post(a+"/dead/replay", s.alarmDeadAction(true))
	r.With(member).Post(a+"/dead/purge", s.alarmDeadAction(false))
	r.With(member).Delete(a+"/{key}", s.cancelAlarm)
}

// qscope checks the service and loads {project}/{env} through the org (scope).
func (s *server) qscope(w http.ResponseWriter, r *http.Request) (orgID, projectID, envID string, ok bool) {
	if !s.scope(w, r) {
		return "", "", "", false
	}
	if s.d.Queues == nil {
		s.writeError(w, r, unavailable("queues"))
		return "", "", "", false
	}
	return s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "env"), true
}

// queueRegion is ?region= of the queue routes: the Valkey cell the call works on ("": the home
// cell). The alarm queue has no region: alarms live in the home cell.
func queueRegion(w http.ResponseWriter, r *http.Request, s *server, name string) (string, bool) {
	if name == queues.AlarmQueue {
		return "", true
	}
	return regionParam(w, r, s)
}

// queueName is {name}; the internal alarm queue is not a queue of the API.
func queueName(r *http.Request) string {
	n := chi.URLParam(r, "name")
	if strings.HasPrefix(n, "_") {
		return "-" // never valid: 404
	}
	return n
}

func (s *server) listQueues(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	region, ok := regionParam(w, r, s)
	if !ok {
		return
	}
	l, err := s.d.Queues.QueuesIn(r.Context(), org, project, env, region)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": l, "next": ""})
}

func (s *server) getQueue(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	region, ok := regionParam(w, r, s)
	if !ok {
		return
	}
	v, err := s.d.Queues.QueueIn(r.Context(), org, project, env, queueName(r), region)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) createQueue(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	var in capabilities.QueueInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.Queues.CreateQueue(r.Context(), org, project, env, in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "queue.create", "environment:"+env, map[string]any{"queue": v.Name, "mode": v.Mode})
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) patchQueue(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	var in capabilities.QueueInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.Name != "" && in.Name != chi.URLParam(r, "name") {
		s.writeError(w, r, invalid("name", "a queue cannot be renamed"))
		return
	}
	v, changed, err := s.d.Queues.UpdateQueue(r.Context(), org, project, env, queueName(r), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(changed) > 0 {
		s.audit(r, s.org(r), "queue.update", "environment:"+env, map[string]any{"queue": v.Name, "changed": changed})
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteQueue(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	name := queueName(r)
	if err := s.d.Queues.DeleteQueue(r.Context(), org, project, env, name); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "queue.delete", "environment:"+env, map[string]any{"queue": name})
	noContent(w)
}

// sendBody bounds a test message: 256 KiB as base64 in JSON.
const sendBody = 1 << 20

func (s *server) sendQueueMessage(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	var in queues.MessageInput
	if err := decode(w, r, &in, sendBody); err != nil {
		s.writeError(w, r, err)
		return
	}
	name := queueName(r)
	region, ok := queueRegion(w, r, s, name)
	if !ok {
		return
	}
	res, err := s.d.Queues.SendMessageIn(r.Context(), org, project, env, name, region, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	meta := map[string]any{"queue": name, "id": res.ID}
	if region != "" {
		meta["region"] = region
	}
	s.audit(r, s.org(r), "queue.send", "environment:"+env, meta)
	writeJSON(w, http.StatusCreated, res)
}

func (s *server) getQueueMessage(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	region, ok := queueRegion(w, r, s, queueName(r))
	if !ok {
		return
	}
	v, err := s.d.Queues.MessageIn(r.Context(), org, project, env, queueName(r), chi.URLParam(r, "id"), region)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deliveries(w http.ResponseWriter, r *http.Request, name string) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, queues.LogKeep)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	region, ok := queueRegion(w, r, s, name)
	if !ok {
		return
	}
	l, err := s.d.Queues.DeliveriesIn(r.Context(), org, project, env, name, region, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": l, "next": ""})
}

func (s *server) queueDeliveries(w http.ResponseWriter, r *http.Request) {
	s.deliveries(w, r, queueName(r))
}

func (s *server) alarmDeliveries(w http.ResponseWriter, r *http.Request) {
	s.deliveries(w, r, queues.AlarmQueue)
}

func (s *server) dead(w http.ResponseWriter, r *http.Request, name string) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	region, ok := queueRegion(w, r, s, name)
	if !ok {
		return
	}
	l, next, err := s.d.Queues.DeadLettersIn(r.Context(), org, project, env, name, region, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": l, "next": next})
}

func (s *server) queueDLQ(w http.ResponseWriter, r *http.Request) { s.dead(w, r, queueName(r)) }

func (s *server) alarmDead(w http.ResponseWriter, r *http.Request) { s.dead(w, r, queues.AlarmQueue) }

type dlqActionReq struct {
	IDs []string `json:"ids"`
	All bool     `json:"all"`
}

func (s *server) dlqAction(w http.ResponseWriter, r *http.Request, name string, replay bool, action string) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	var in dlqActionReq
	if err := decode(w, r, &in, 128<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	region, ok := queueRegion(w, r, s, name)
	if !ok {
		return
	}
	var n int
	var err error
	if replay {
		n, err = s.d.Queues.ReplayIn(r.Context(), org, project, env, name, region, in.IDs, in.All)
	} else {
		n, err = s.d.Queues.PurgeIn(r.Context(), org, project, env, name, region, in.IDs, in.All)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	meta := map[string]any{"count": n, "all": in.All}
	if name != queues.AlarmQueue {
		meta["queue"] = name
	}
	if region != "" {
		meta["region"] = region
	}
	s.audit(r, s.org(r), action, "environment:"+env, meta)
	key := "purged"
	if replay {
		key = "replayed"
	}
	writeJSON(w, http.StatusOK, map[string]int{key: n})
}

func (s *server) queueDLQAction(replay bool) http.HandlerFunc {
	action := "queue.dlq_purge"
	if replay {
		action = "queue.dlq_replay"
	}
	return func(w http.ResponseWriter, r *http.Request) { s.dlqAction(w, r, queueName(r), replay, action) }
}

func (s *server) alarmDeadAction(replay bool) http.HandlerFunc {
	action := "alarm.dead_purge"
	if replay {
		action = "alarm.dead_replay"
	}
	return func(w http.ResponseWriter, r *http.Request) { s.dlqAction(w, r, queues.AlarmQueue, replay, action) }
}

func (s *server) listAlarms(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.Queues.Alarms(r.Context(), org, project, env, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putAlarmTarget(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	var in capabilities.AlarmTargetInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.Queues.SetAlarmTarget(r.Context(), org, project, env, in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "alarm.target", "environment:"+env, map[string]any{"consumer_service_id": in.ConsumerServiceID, "path": in.Path})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteAlarmTarget(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	if err := s.d.Queues.DeleteAlarmTarget(r.Context(), org, project, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "alarm.target", "environment:"+env, map[string]any{"removed": true})
	noContent(w)
}

func (s *server) getAlarmMessage(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	v, err := s.d.Queues.MessageIn(r.Context(), org, project, env, queues.AlarmQueue, chi.URLParam(r, "id"), "")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

func (s *server) cancelAlarm(w http.ResponseWriter, r *http.Request) {
	org, project, env, ok := s.qscope(w, r)
	if !ok {
		return
	}
	key := chi.URLParam(r, "key")
	if err := s.d.Queues.CancelAlarm(r.Context(), org, project, env, key); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "alarm.cancel", "environment:"+env, map[string]any{"key": key})
	noContent(w)
}
