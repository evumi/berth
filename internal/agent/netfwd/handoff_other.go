//go:build !unix

package netfwd

func fdLimit() int { return 1 << 30 }
