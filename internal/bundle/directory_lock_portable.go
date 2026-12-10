package bundle

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const directoryEditLock = TemporaryEntryPrefix + "edit-lock"

// portableLockPath finds the persistent lock state before choosing a free
// name. A legacy layer can occupy the default name or any numbered name.
func portableLockPath(dir string) (string, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false, err
	}
	used := make(map[string]bool)
	empty := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		key := strings.ToLower(name)
		used[key] = true
		if !entry.IsDir() || !isPortableLockName(key) {
			continue
		}
		_, err := os.Lstat(filepath.Join(dir, name, fileVersions))
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
		state := filepath.Join(dir, name)
		// Look for initialized state before reusing an empty candidate.
		// A legacy layer may be temporarily absent during replacement.
		for _, marker := range []string{"lock", "generation", "held"} {
			if _, err := os.Lstat(filepath.Join(state, marker)); err == nil {
				return state, true, nil
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", false, err
			}
		}
		// An empty candidate can be left by another initializer.
		// Recheck the manifest in case an ordinary rename just filled it.
		if info, err := os.Lstat(state); err == nil && info.IsDir() {
			if _, err := os.Lstat(filepath.Join(state, fileVersions)); errors.Is(err, fs.ErrNotExist) {
				empty[name] = true
			} else if err != nil {
				return "", false, err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
	}
	name := directoryEditLock
	for i := 1; used[name] && !empty[name]; i++ {
		name = directoryEditLock + "-" + strconv.Itoa(i)
	}
	return filepath.Join(dir, name), empty[name], nil
}

func isPortableLockName(name string) bool {
	if name == directoryEditLock {
		return true
	}
	suffix, ok := strings.CutPrefix(name, directoryEditLock+"-")
	n, err := strconv.Atoi(suffix)
	return ok && err == nil && n > 0 && strconv.Itoa(n) == suffix
}

func createLockState(lock string, exists bool) error {
	if exists {
		return nil
	}
	if err := os.Mkdir(lock, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	return os.Chmod(lock, 0o755)
}

// lockDirectoryWithMkdir coordinates writers on filesystems without flock.
// The generation changes before each edit and survives release so readers
// can detect edits that start and finish within a single read.
func lockDirectoryWithMkdir(dir string, edit bool) (func(), error) {
	if !edit {
		return func() {}, nil
	}
	lock, exists, err := portableLockPath(dir)
	if err != nil {
		return nil, err
	}
	if err := createLockState(lock, exists); err != nil {
		return nil, err
	}
	held := filepath.Join(lock, "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		return nil, fmt.Errorf("acquire bundle edit lock %s: %w", held, err)
	}
	unlock := func() { _ = os.RemoveAll(held) }
	staged := filepath.Join(held, "generation")
	if err := os.WriteFile(staged, []byte(rand.Text()), 0o644); err != nil {
		unlock()
		return nil, err
	}
	if err := os.Chmod(staged, 0o644); err != nil {
		unlock()
		return nil, err
	}
	if err := os.Rename(staged, filepath.Join(lock, "generation")); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func portableReadGeneration(dir string) (string, error) {
	lock, exists, err := portableLockPath(dir)
	if err != nil || !exists {
		return "", err
	}
	// Sample held on both sides of the token read. This prevents a
	// reader from starting on the new token while its writer is active.
	checkHeld := func() error {
		if _, err := os.Lstat(filepath.Join(lock, "held")); err == nil {
			return fmt.Errorf("bundle edit lock %s is held; retry the read", lock)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := checkHeld(); err != nil {
		return "", err
	}
	generation := filepath.Join(lock, "generation")
	info, err := os.Lstat(generation)
	var raw []byte
	if err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("invalid bundle edit generation %s: expected a regular file", generation)
		}
		raw, err = os.ReadFile(generation)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := checkHeld(); err != nil {
		return "", err
	}
	// On Windows a reader can start just before the first writer creates
	// the advisory lock. Detect that transition too.
	_, err = os.Lstat(filepath.Join(lock, "lock"))
	if err == nil {
		return "lock:" + string(raw), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return string(raw), nil
}
