//go:build windows

package fsutil

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockedRegion names the byte the lock covers, far past the end of any lock
// file: LockFileEx is mandatory, so a lock over the content would stop every
// other handle, the holder's included, from reading or writing it.
func lockedRegion() *windows.Overlapped {
	return &windows.Overlapped{OffsetHigh: 1 << 30}
}

func tryLock(file *os.File) (bool, error) {
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, lockedRegion())
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

func unlock(file *os.File) error {
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, lockedRegion())
}
