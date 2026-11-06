package deploy

// BuildLogHook receives every chunk written to a deployment log, after redaction and in the
// order it was stored (log drains). It is called synchronously, so implementations must only
// enqueue and return.
type BuildLogHook interface {
	PublishBuild(orgID, deploymentID string, data []byte)
}

// SetBuildLogHook installs h (nil removes it). Call before Run.
func (o *Orchestrator) SetBuildLogHook(h BuildLogHook) {
	o.hub.mu.Lock()
	o.hub.onBuildLog = nil
	if h != nil {
		o.hub.onBuildLog = h.PublishBuild
	}
	o.hub.mu.Unlock()
}
