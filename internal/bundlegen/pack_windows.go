//go:build windows

package bundlegen

import (
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

// Pack writes a deterministic archive from a pinned bundle directory. It
// rejects link entries and checks the output's existing ancestors.
func Pack(bundleDir, output string) error {
	root, err := os.OpenRoot(bundleDir)
	if err != nil {
		return fmt.Errorf("open bundle directory: %w", err)
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("stat bundle directory: %w", err)
	}
	if err := outputOutsideBundle(info, output); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	if err := outputOutsideBundle(info, output); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(output), ".wavefront-bundle-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		return writePackedBundle(tmp, view, gzip.DefaultCompression, string(filepath.Separator))
	}); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := Verify(tmp.Name()); err != nil {
		return fmt.Errorf("verify packed archive: %w", err)
	}
	if err := os.Rename(tmp.Name(), output); err != nil {
		return fmt.Errorf("install archive: %w", err)
	}
	return nil
}

func outputOutsideBundle(bundleInfo os.FileInfo, output string) error {
	p, err := filepath.Abs(filepath.Dir(output))
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	for {
		if _, e := os.Stat(p); e == nil {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return fmt.Errorf("resolve output directory: %w", err)
			}
			inside, err := pathWithin(resolved, bundleInfo)
			if err != nil {
				return fmt.Errorf("check archive output containment: %w", err)
			}
			if inside {
				return fmt.Errorf("archive output must be outside the canonical bundle directory")
			}
		}
		n := filepath.Dir(p)
		if n == p {
			break
		}
		p = n
	}
	return nil
}

func pathWithin(dir string, ancestor os.FileInfo) (bool, error) {
	for {
		info, err := os.Stat(dir)
		if err != nil {
			return false, err
		}
		if os.SameFile(ancestor, info) {
			return true, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil
		}
		dir = parent
	}
}
