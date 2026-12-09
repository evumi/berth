package cloudprov

// DefaultRegistry registers all built-in production cloud providers.
// Subpackages register via RegisterBuiltins in cloudprov/builtin to avoid import cycles.
func (r *Registry) Has(kind string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for k := range r.factories {
		if string(k) == kind {
			return true
		}
	}
	return false
}
