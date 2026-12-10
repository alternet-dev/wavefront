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

var errDirectoryChanged = errors.New("bundle directory changed during the read; retry")

func createLockState(dir, lock string) error {
	root, err := os.Stat(dir)
	if err != nil {
		return err
	}
	// The creator owns the lock directory and needs to write to it, even if the
	// bundle grants that access only to its group.
	mode := root.Mode()&(os.ModePerm|os.ModeSetgid) | 0o700
	if err := os.Mkdir(lock, mode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			info, statErr := os.Lstat(lock)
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
	if err := matchLockGroup(lock, root); err != nil {
		return err
	}
	return os.Chmod(lock, mode)
}

// lockDirectoryWithMkdir coordinates writers on filesystems without flock.
// The generation changes before each edit and survives release so readers
// can detect edits that start and finish within a single read.
func lockDirectoryWithMkdir(dir string, edit bool) (func(), error) {
	if !edit {
		return func() {}, nil
	}
	lock := filepath.Join(dir, directoryEditLock)
	if err := createLockState(dir, lock); err != nil {
		return nil, err
	}
	held := filepath.Join(lock, "held")
	if err := os.Mkdir(held, 0o755); err != nil {
		return nil, fmt.Errorf("acquire bundle edit lock %s: %w", held, err)
	}
	unlock := func() { _ = os.RemoveAll(held) }
	if err := os.Chmod(held, 0o755); err != nil {
		unlock()
		return nil, err
	}
	if err := publishEditGeneration(lock); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// publishEditGeneration gives a held lock a new token. The hold is active for
// readers once its token becomes the live generation. A hold left behind
// during acquisition still excludes other editors.
func publishEditGeneration(lock string) error {
	token := []byte(rand.Text())
	if err := writeEditRecord(filepath.Join(lock, "held", "generation"), token); err != nil {
		return err
	}
	return writeEditRecord(filepath.Join(lock, "generation"), token)
}

// RestoreLayer returns a staged layer to its live path when publication fails.
// Under the portable lock it publishes a new generation first. Otherwise a
// read that found the layer missing would see the same bundle root before and
// after, and accept the result.
func RestoreLayer(staged, live string) error {
	lock := filepath.Join(filepath.Dir(live), directoryEditLock)
	_, err := os.Lstat(filepath.Join(lock, "held"))
	if err == nil {
		err = publishEditGeneration(lock)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return err
	}
	return os.Rename(staged, live)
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
		if err != nil {
			return "", false, err
		}
		active = held == generation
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
		err = errDirectoryChanged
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
			return nil, errDirectoryChanged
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
		err = errDirectoryChanged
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
