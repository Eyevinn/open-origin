//go:build unix

package store

import (
	"errors"
	"os"
	"syscall"
)

// lockFile takes an advisory lock on file without waiting: exclusive, or shared
// when shared is set. It is flock and not fcntl, so the lock belongs to the open
// file rather than the process: two opens in one process exclude each other as
// two processes do, and closing some other handle to the same file releases
// nothing. A lock another holder has is errHeld.
func lockFile(file *os.File, shared bool) error {
	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}
	err := syscall.Flock(int(file.Fd()), how|syscall.LOCK_NB) //nolint:gosec // a descriptor fits an int
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errHeld
	}
	return err
}
