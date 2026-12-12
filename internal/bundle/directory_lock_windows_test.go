package bundle

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestManifestLinkWindowsVolumeNames(t *testing.T) {
	const share = `\\server\share`
	for _, tc := range []struct {
		root, target string
		ok           bool
	}{
		{`C:\`, `c:\bundle\manifest`, true},
		{`C:\`, share + `\manifest`, false},
		{share, `\\server\other\manifest`, false},
		{share, share + `\bundle\manifest`, true},
	} {
		if _, ok := relativeLinkPath(tc.root, tc.target); ok != tc.ok {
			t.Errorf("relativeLinkPath(%q, %q) accepted = %t, want %t", tc.root, tc.target, ok, tc.ok)
		}
	}
}

func TestDirectoryWindowsReadFallsBackWhenLockingIsUnsupported(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, directoryEditLock)
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lock := func(windows.Handle, uint32, uint32, uint32, uint32, *windows.Overlapped) error {
		return windows.ERROR_NOT_SUPPORTED
	}
	run := func(read func() error) error {
		return readDirectory(dir, root.FS(), func() (func(), error) {
			return lockWindowsDirectoryForRead(root, lock)
		}, read)
	}
	if err := run(func() error {
		// Leave a portable hold behind when the editor exits.
		_, err := lockWindowsDirectoryForWrite(root, lock)
		return err
	}); !errors.Is(err, ErrDirectoryChanged) {
		t.Errorf("overlapping edit: %v, want a retry", err)
	}
	if err := run(func() error { return nil }); err != nil {
		t.Errorf("read after interrupted edit: %v", err)
	}
	lock = func(windows.Handle, uint32, uint32, uint32, uint32, *windows.Overlapped) error {
		return windows.ERROR_ACCESS_DENIED
	}
	if err := run(func() error { return nil }); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("lock access denied: %v, want the permission error", err)
	}
}
