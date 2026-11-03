//go:build !linux

package main

// harden is a no-op on non-Linux builds (release binaries are linux/amd64 and linux/arm64
// only; this keeps the package buildable and vettable on a development machine of any OS).
func harden() {}
