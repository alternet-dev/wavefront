//go:build darwin || linux

package bundlegen

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPackViewHoldsReadLockThroughArchiveWalk(t *testing.T) {
	dir := t.TempDir()
	writer, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(writer)
	if err := readPackView(dir, func(packView) error {
		err := unix.Flock(writer, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			t.Errorf("writer lock during archive walk = %v, want contention", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(writer, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Errorf("writer lock after archive walk: %v", err)
	}
}
