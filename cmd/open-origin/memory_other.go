//go:build !linux && !darwin

package main

// physicalMemory is zero where this build reads no physical memory, so a
// RAM-only node's windows are judged against nothing and never warned about.
func physicalMemory() int64 { return 0 }
