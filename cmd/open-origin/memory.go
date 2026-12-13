package main

import (
	"os"
	"path"
	"strconv"
	"strings"
)

// visibleMemory is what a RAM-only node's windows are judged against
// (warnIfTheRAMCannotHoldTheWindows). It is a variable so this package's tests
// run every node on one size, set once before any test runs (TestMain), rather
// than on the size of the machine running them.
var visibleMemory = memoryTheProcessCanSee

// memoryTheProcessCanSee is the memory this process can use (#2677 row 13):
// the cgroup's memory.max where one is set, else physical memory, and the
// smaller of the two where both are read, so a container is judged by its
// limit and a cgroup above the machine by the machine. Zero when neither can
// be read, which judges nothing.
func memoryTheProcessCanSee() int64 {
	return smallerKnown(physicalMemory(), cgroupMemoryLimit(os.ReadFile))
}

// smallerKnown is the smaller of physical and limit, where zero is "not read"
// and loses to any number that was.
func smallerKnown(physical, limit int64) int64 {
	if limit > 0 && (physical == 0 || limit < physical) {
		return limit
	}
	return physical
}

// cgroupMemoryLimit is the smallest cgroup v2 memory.max on this process's
// cgroup path, from its own group up to the root, since a parent's limit bounds
// every group under it. Zero when no group sets one: "max" everywhere on the
// path, a system with no cgroups (every one but Linux), or a Linux host on
// cgroup v1 or the hybrid layout, whose /proc/self/cgroup has no "0::" line or
// whose unified hierarchy is not mounted at /sys/fs/cgroup. Physical memory
// then stands alone.
func cgroupMemoryLimit(read func(string) ([]byte, error)) int64 {
	self, err := read("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	group := ""
	for line := range strings.Lines(string(self)) {
		if found, unified := strings.CutPrefix(strings.TrimSpace(line), "0::"); unified {
			group = found
		}
	}
	if !strings.HasPrefix(group, "/") {
		return 0
	}
	var least int64
	for dir := group; ; dir = path.Dir(dir) {
		if limit, err := read(path.Join("/sys/fs/cgroup", dir, "memory.max")); err == nil {
			bytes, err := strconv.ParseInt(strings.TrimSpace(string(limit)), 10, 64)
			if err == nil && bytes > 0 && (least == 0 || bytes < least) {
				least = bytes
			}
		}
		if dir == "/" {
			return least
		}
	}
}
