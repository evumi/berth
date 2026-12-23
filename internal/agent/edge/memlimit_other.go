//go:build !linux && !darwin

package edge

func detectSystemMemory() int64 { return 0 }
