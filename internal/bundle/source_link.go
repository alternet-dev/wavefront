package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func canonicalBundleDir(dir string) (string, error) {
	if runtime.GOOS == "windows" {
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		dir = absolute
	} else if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		// A parent step can follow a symlink. Join and Abs would clean
		// it before the filesystem has selected the parent.
		dir = wd + string(filepath.Separator) + dir
	}
	return filepath.EvalSymlinks(dir)
}

func relativeLinkPath(dir, target string) (string, bool) {
	rel, err := filepath.Rel(dir, target)
	return rel, err == nil && filepath.IsLocal(rel)
}

// relativeManifestLink returns a path only after matching the resolved
// ancestor to the opened bundle. A missing file under that ancestor retains
// its original lookup error.
func relativeManifestLink(dir string, pinned fs.FileInfo, target string) (string, error) {
	var resolved string
	var err error
	stat := os.Stat
	if volume := filepath.VolumeName(dir); volume != "" {
		// Open only the configured volume. A lookup through this handle
		// cannot follow an absolute reparse point onto another share.
		root, openErr := os.OpenRoot(volume + string(filepath.Separator))
		if openErr != nil {
			return "", openErr
		}
		defer root.Close()
		resolved, err = resolveVolumeLink(root, target)
		stat = func(name string) (fs.FileInfo, error) {
			rel, ok := relativeLinkPath(root.Name(), name)
			if !ok {
				return nil, fs.ErrInvalid
			}
			return root.Stat(rel)
		}
	} else {
		resolved, err = filepath.EvalSymlinks(target)
		var missing *fs.PathError
		if errors.Is(err, fs.ErrNotExist) && errors.As(err, &missing) {
			// EvalSymlinks reports the first missing component after
			// expanding aliases.
			resolved = missing.Path
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	rel, ok := relativeLinkPath(dir, resolved)
	if !ok || rel == "." {
		return "", fs.ErrInvalid
	}
	// Stat the ancestor with the target's spelling. Windows Rel folds
	// case even when the filesystem distinguishes two directory names.
	ancestor := resolved
	for range strings.SplitSeq(rel, string(filepath.Separator)) {
		ancestor = filepath.Dir(ancestor)
	}
	info, statErr := stat(ancestor)
	if statErr != nil || !os.SameFile(pinned, info) {
		return "", fs.ErrInvalid
	}
	return rel, err
}

// resolveVolumeLink resolves Windows path components relative to one drive or
// share. Check each link's destination before looking up any part of it.
func resolveVolumeLink(volume *os.Root, target string) (string, error) {
	const maxLinks = 255 // same bound as filepath.EvalSymlinks
	for range maxLinks + 1 {
		rel, ok := relativeLinkPath(volume.Name(), target)
		if !ok {
			return "", fs.ErrInvalid
		}
		dir := "."
		for {
			part, rest, more := strings.Cut(rel, string(filepath.Separator))
			name := filepath.Join(dir, part)
			info, err := volume.Lstat(name)
			if err != nil {
				return filepath.Join(volume.Name(), name), err
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				link, err := volume.Readlink(name)
				if err != nil {
					return "", err
				}
				if link == "" {
					return "", fs.ErrInvalid
				}
				if !filepath.IsAbs(link) {
					if filepath.VolumeName(link) != "" || os.IsPathSeparator(link[0]) {
						return "", fs.ErrInvalid
					}
					link = filepath.Join(volume.Name(), dir, link)
				}
				target = filepath.Join(link, rest)
				break
			}
			if !more {
				return filepath.Join(volume.Name(), name), nil
			}
			dir, rel = name, rest
		}
	}
	return "", errors.New("too many symbolic links in manifest path")
}
