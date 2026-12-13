package main

import "golang.org/x/sys/unix"

// physicalMemory is the machine's RAM in bytes, zero when it cannot be read.
func physicalMemory() int64 {
	var info unix.Sysinfo_t
	if unix.Sysinfo(&info) != nil {
		return 0
	}
	return int64(uint64(info.Totalram) * uint64(info.Unit))
}
