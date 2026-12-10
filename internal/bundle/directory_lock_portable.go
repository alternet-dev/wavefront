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
)

const directoryEditLock = TemporaryEntryPrefix + "edit-lock"
const maxEditGenerationBytes = 128

func createLockState(dir, lock string) error {
	root, err := os.Stat(dir)
	if err != nil {
		return err
	}
	mode := root.Mode() & (os.ModePerm | os.ModeSetgid)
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
	token := []byte(rand.Text())
	// A hold is active for readers once its token becomes the live generation.
	// A hold left behind during acquisition still excludes other editors.
	if err := writeEditRecord(filepath.Join(held, "generation"), token); err != nil {
		unlock()
		return nil, err
	}
	if err := writeEditRecord(filepath.Join(lock, "generation"), token); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func portableReadGeneration(source fs.FS) (string, error) {
	info, err := fs.Lstat(source, directoryEditLock)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	generation, err := readEditGeneration(source, path.Join(directoryEditLock, "generation"))
	if err != nil {
		return "", err
	}
	if generation != "" {
		held, err := readEditGeneration(source, path.Join(directoryEditLock, "held", "generation"))
		if err != nil {
			return "", err
		}
		if held == generation {
			return "", fmt.Errorf("bundle edit lock %s is held; retry the read", directoryEditLock)
		}
	}
	// On Windows a reader can start just before the first writer creates
	// the advisory lock. Detect that transition too.
	_, err = fs.Lstat(source, path.Join(directoryEditLock, "lock"))
	if err == nil {
		return "lock:" + generation, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return generation, nil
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
