//go:build !linux

package main

// keepFiles has nothing to do here: rebuild runs a commit's code on Linux only.
func keepFiles() error { return nil }
