package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

type manifestLinkRoot struct {
	dir              string // absolute spelling of the resolved bundle path
	volume           string // Windows drive or share containing dir
	configuredVolume string // Windows drive or share containing the deployment alias
}

func manifestRootFor(dir string) (string, manifestLinkRoot) {
	if runtime.GOOS == "windows" {
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return dir, manifestLinkRoot{}
		}
		dir = absolute
	}
	// Resolve deployment aliases once. On Unix a relative result stays
	// relative to the process's working directory when the lock opens it.
	openDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir, manifestLinkRoot{}
	}
	absolute := openDir
	if !filepath.IsAbs(openDir) {
		// Only absolute manifest links need this spelling. Get the physical
		// working directory so a deployment alias in PWD cannot redirect it.
		wd, err := syscall.Getwd()
		if err != nil {
			return openDir, manifestLinkRoot{}
		}
		absolute = filepath.Join(wd, openDir)
	}
	return openDir, manifestLinkRoot{
		dir:              absolute,
		volume:           filepath.VolumeName(absolute),
		configuredVolume: filepath.VolumeName(dir),
	}
}

func relativeLinkPath(dir, target string) (string, bool) {
	rel, err := filepath.Rel(dir, target)
	return rel, err == nil && filepath.IsLocal(rel)
}

// relativeManifestLink returns a path only after matching the resolved
// ancestor to the opened bundle. A missing file under that ancestor retains
// its original lookup error.
func (r manifestLinkRoot) relativeManifestLink(pinned fs.FileInfo, target string) (string, error) {
	var resolved string
	var err error
	stat := os.Stat
	if r.volume != "" {
		// Both volume names come from the bundle configuration. Never open
		// a drive or share supplied by a manifest link.
		root, openErr := os.OpenRoot(r.volume + string(filepath.Separator))
		if openErr != nil {
			return "", openErr
		}
		defer root.Close()
		volumes := []*os.Root{root}
		if r.configuredVolume != "" && !strings.EqualFold(r.configuredVolume, r.volume) {
			aliasVolume, err := os.OpenRoot(r.configuredVolume + string(filepath.Separator))
			if err == nil {
				defer aliasVolume.Close()
				volumes = append(volumes, aliasVolume)
			}
		}
		resolved, err = resolveVolumeLink(target, volumes...)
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
	// Preserve the target's spelling for both the identity check and Rel.
	for ancestor := filepath.Dir(resolved); ; ancestor = filepath.Dir(ancestor) {
		if sameManifestDir(r.dir, ancestor) {
			info, statErr := stat(ancestor)
			rel, ok := relativeLinkPath(ancestor, resolved)
			if statErr == nil && os.SameFile(pinned, info) && ok && rel != "." {
				return rel, err
			}
			break
		}
		if ancestor == filepath.Dir(ancestor) {
			break
		}
	}
	return "", fs.ErrInvalid
}

func sameManifestDir(dir, ancestor string) bool {
	// UNC share roots can occur with or without their trailing separator.
	dir = strings.TrimSuffix(dir, string(filepath.Separator))
	ancestor = strings.TrimSuffix(ancestor, string(filepath.Separator))
	const foldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	return dir == ancestor || (foldCase && strings.EqualFold(dir, ancestor))
}

// resolveVolumeLink checks each Windows link hop against the bundle's
// volumes before looking up any part of its destination.
func resolveVolumeLink(target string, volumes ...*os.Root) (string, error) {
	const maxLinks = 255 // same bound as filepath.EvalSymlinks
	for range maxLinks + 1 {
		var volume *os.Root
		var rel string
		for _, root := range volumes {
			if path, ok := relativeLinkPath(root.Name(), target); ok {
				volume, rel = root, path
				break
			}
		}
		if volume == nil {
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
