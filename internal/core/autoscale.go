package core

import "time"

// TriggerScale is the Deployment.Trigger of an in-place scale: the live image and the saved
// configuration are reused, instances are added or removed until Service.Replicas of them
// serve, and the others are never touched.
const TriggerScale = "scale"

// Replica bounds of any service.
const (
	MinReplicas = 1
	MaxReplicas = 20
)

// Autoscale lets the panel move Service.Replicas between Min and Max in production from
// measured load. At least one target is set; with several, the one asking for the most
// replicas decides.
type Autoscale struct {
	Min int `json:"min"`
	Max int `json:"max"`
	// CPUPercent and MemoryPercent are the wanted average use of the instance limit (so the
	// matching limit must be set). QPSPerReplica is the wanted requests per second of one
	// replica, measured at the ingress (so the service needs a public HTTP domain).
	// P95LatencyMS and InFlightPerReplica use the edge proxy's 30s latency histogram and
	// in-flight request counter.
	CPUPercent         int     `json:"cpu_percent,omitempty"`
	MemoryPercent      int     `json:"memory_percent,omitempty"`
	QPSPerReplica      int     `json:"qps_per_replica,omitempty"`
	P95LatencyMS       int     `json:"p95_latency_ms,omitempty"`
	InFlightPerReplica float64 `json:"in_flight_per_replica,omitempty"`
}

// Clamp keeps n inside the autoscale bounds.
func (a *Autoscale) Clamp(n int) int { return min(max(n, a.Min), a.Max) }

// ReplicasIn is how many copies of the service an environment of kind runs. An autoscaled
// service's Replicas follows production load, so its previews run one copy.
func (s *Service) ReplicasIn(kind EnvKind) int {
	if s.Autoscale != nil && kind == EnvPreview {
		return 1
	}
	return max(s.Replicas, 1)
}

// Who asked for a scale.
const (
	ScaleActorAutoscale = "autoscale"
)

// ScaleEvent records one change of a service's replica count in an environment, or an
// autoscale decision that could not be carried out.
type ScaleEvent struct {
	ID            string `json:"id"`
	OrgID         string `json:"org_id"`
	ServiceID     string `json:"service_id"`
	EnvironmentID string `json:"environment_id"`
	// DeploymentID is the scale deployment that carries the change out ("" when nothing was
	// queued: Blocked).
	DeploymentID string `json:"deployment_id,omitempty"`
	From         int    `json:"from"`
	To           int    `json:"to"`
	// Actor is a user id, or ScaleActorAutoscale.
	Actor string `json:"actor"`
	// Reason is one sentence without secrets, e.g. "CPU 91% of the limit (target 70%)".
	Reason string `json:"reason"`
	// Blocked: the autoscaler wanted To but could not queue it (Reason says why).
	Blocked bool      `json:"blocked,omitempty"`
	At      time.Time `json:"at"`
}
