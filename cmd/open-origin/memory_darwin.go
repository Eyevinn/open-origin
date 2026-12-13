package main

import "golang.org/x/sys/unix"

// physicalMemory is the machine's RAM in bytes, zero when it cannot be read.
func physicalMemory() int64 {
	bytes, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return int64(bytes)
}
