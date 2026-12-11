package bundle

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
)

const directoryEditLock = TemporaryEntryPrefix + "edit-lock"
const maxEditGenerationBytes = 128

// ErrDirectoryChanged tells readers to retry after an overlapping edit.
var ErrDirectoryChanged = errors.New("bundle directory changed during the read; retry")

func createLockState(root *os.Root, lock string) error {
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	mode := lockStateMode(info.Mode())
	if err := root.Mkdir(lock, mode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			info, statErr := root.Lstat(lock)
			if statErr != nil {
				return statErr
			}
			if info.IsDir() {
				return nil
			}
		}
		return err
	}
	// Keep the bundle's shared access even under a stricter umask.
	if err := matchLockGroup(root, lock, info); err != nil {
		return err
	}
	return root.Chmod(lock, mode)
}

func lockStateMode(bundleMode fs.FileMode) fs.FileMode {
	// The creator owns the lock state and needs to write to it, even if the
	// bundle grants write access only to its group.
	return bundleMode&(os.ModePerm|os.ModeSetgid) | 0o700
}

// lockDirectoryWithMkdir coordinates writers on filesystems without flock.
// The generation changes before each edit and survives release so readers
// can detect edits that start and finish within a single read.
func lockDirectoryWithMkdir(root *os.Root) (func(), error) {
	if err := createLockState(root, directoryEditLock); err != nil {
		return nil, err
	}
	held := filepath.Join(directoryEditLock, "held")
	if err := root.Mkdir(held, 0o755); err != nil {
		return nil, fmt.Errorf("acquire bundle edit lock %s: %w", held, err)
	}
	unlock := func() { _ = root.RemoveAll(held) }
	if err := root.Chmod(held, 0o755); err != nil {
		unlock()
		return nil, err
	}
	if err := publishEditGeneration(root); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// publishEditGeneration gives a held lock a new token. The hold is active for
// readers once its token becomes the live generation. A hold left behind
// during acquisition still excludes other editors.
func publishEditGeneration(root *os.Root) error {
	token := []byte(rand.Text())
	if err := writeEditRecord(root, filepath.Join(directoryEditLock, "held", "generation"), token); err != nil {
		return err
	}
	return writeEditRecord(root, filepath.Join(directoryEditLock, "generation"), token)
}

// RestoreLayer returns a staged layer to its live path when publication fails.
// Under the portable lock it publishes a new generation first. Otherwise a
// read that found the layer missing would see the same bundle root before and
// after, and accept the result.
func RestoreLayer(root *os.Root, staged, live string) error {
	_, err := root.Lstat(filepath.Join(directoryEditLock, "held"))
	if err == nil {
		err = publishEditGeneration(root)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return err
	}
	return root.Rename(staged, live)
}

// portableReadGeneration returns the live generation and whether its editor
// still holds the lock. An interrupted editor holds it until someone clears it.
func portableReadGeneration(source fs.FS) (string, bool, error) {
	info, err := fs.Lstat(source, directoryEditLock)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	generation, err := readEditGeneration(source, path.Join(directoryEditLock, "generation"))
	if err != nil {
		return "", false, err
	}
	active := false
	if generation != "" {
		held, err := readEditGeneration(source, path.Join(directoryEditLock, "held", "generation"))
		// An editor can die between mkdir under a strict umask and chmod.
		// Treat a private hold as possibly active and still check the root.
		if err != nil && !errors.Is(err, fs.ErrPermission) {
			return "", false, err
		}
		active = err != nil || held == generation
	}
	// On Windows a reader can start just before the first writer creates
	// the advisory lock. Detect that transition too.
	_, err = fs.Lstat(source, path.Join(directoryEditLock, "lock"))
	if err == nil {
		return "lock:" + generation, active, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	return generation, active, nil
}

func checkReadGeneration(source fs.FS, before string) error {
	after, _, err := portableReadGeneration(source)
	if err == nil && before != after {
		err = ErrDirectoryChanged
	}
	return err
}

// rootEntries describes the entries an edit can change. Edits publish by
// renaming complete layers and manifests into or out of the bundle root.
func rootEntries(source fs.FS) ([]fs.FileInfo, error) {
	entries, err := fs.ReadDir(source, ".")
	if err != nil {
		return nil, err
	}
	infos := make([]fs.FileInfo, len(entries))
	for i, entry := range entries {
		infos[i], err = fs.Lstat(source, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrDirectoryChanged
		}
		if err != nil {
			return nil, err
		}
	}
	return infos, nil
}

func checkRootEntries(source fs.FS, before []fs.FileInfo) error {
	after, err := rootEntries(source)
	if err == nil && !slices.EqualFunc(before, after, func(a, b fs.FileInfo) bool {
		return a.Name() == b.Name() && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}) {
		err = ErrDirectoryChanged
	}
	return err
}

func readEditGeneration(source fs.FS, name string) (string, error) {
	info, err := fs.Lstat(source, name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("invalid bundle edit generation %s: expected a regular file", name)
	}
	file, err := source.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxEditGenerationBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxEditGenerationBytes {
		return "", fmt.Errorf("invalid bundle edit generation %s: exceeds %d bytes", name, maxEditGenerationBytes)
	}
	return string(raw), nil
}
