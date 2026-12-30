package core

// MemoryPriority orders services for the kernel's OOM killer when a whole node is out of memory.
// It never changes what one container may use, and it applies when a container is created.
type MemoryPriority string

const (
	MemoryPriorityAuto   MemoryPriority = ""
	MemoryPriorityLow    MemoryPriority = "low"
	MemoryPriorityNormal MemoryPriority = "normal"
	MemoryPriorityHigh   MemoryPriority = "high"
)

// OOM score adjustments, in thousandths of the node's memory added to a process's own use. All
// are positive: Berth's platform containers and the host's processes stay at 0, behind every
// user container, and a rootless engine may not lower a score. The steps are as wide as the range
// allows: the order of two classes only turns around when the more important container uses about
// half of the node's memory more than the other, so a large database outlives small services.
const (
	OOMScoreHigh   = 10
	OOMScoreNormal = 500
	OOMScoreLow    = 1000
	// OOMScoreDisposable is for work that can be repeated: builds, sandboxes and CI runners.
	OOMScoreDisposable = OOMScoreLow
)

func (p MemoryPriority) Valid() bool {
	switch p {
	case MemoryPriorityAuto, MemoryPriorityLow, MemoryPriorityNormal, MemoryPriorityHigh:
		return true
	}
	return false
}

// OOMScoreAdj is the score adjustment of s's containers in an environment of kind env. Previews
// always go first, whatever the service asks for. Automatic means high for databases and
// platform services and normal for the rest.
func (s *Service) OOMScoreAdj(env EnvKind) int {
	if env == EnvPreview {
		return OOMScoreLow
	}
	switch s.Resources.MemoryPriority {
	case MemoryPriorityLow:
		return OOMScoreLow
	case MemoryPriorityNormal:
		return OOMScoreNormal
	case MemoryPriorityHigh:
		return OOMScoreHigh
	}
	if s.Source.Type == SourceDatabase || s.Platform != "" {
		return OOMScoreHigh
	}
	return OOMScoreNormal
}
