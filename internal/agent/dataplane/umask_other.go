//go:build !unix

package dataplane

func umask(m int) int { return 0 }
