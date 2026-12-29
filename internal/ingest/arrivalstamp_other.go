//go:build !linux && !darwin

package ingest

import (
	"syscall"
	"time"
)

// stampSpace is zero where the kernel stamps nothing: every read is on the
// node's own clock, and nothing is ever reported waiting, so the channel's
// positions fall due on the wall clock (dev-2265).
const stampSpace = 0

func stampArrivals(syscall.RawConn) {}

func receiveStamp([]byte) (time.Time, bool) { return time.Time{}, false }

// stamping is true because nothing is asked of the kernel here, so nothing is
// refused: the WARN is for a kernel that refuses (warnUnstamped).
func stamping(syscall.RawConn) bool { return true }

func queued(syscall.RawConn) bool { return false }
