package bundlegen

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

func writePackedBundle(dst *os.File, view bundle.DirectorySnapshot, compression int, directorySuffix string) error {
	gz, err := gzip.NewWriterLevel(dst, compression)
	if err != nil {
		return err
	}
	gz.ModTime, gz.OS = time.Time{}, 255
	tw := tar.NewWriter(gz)
	state := packState{directorySuffix: directorySuffix}
	if err := writeDir(tw, view, ".", &state); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("finish tar archive: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("finish gzip archive: %w", err)
	}
	return nil
}

func writeDir(tw *tar.Writer, view bundle.DirectorySnapshot, dir string, state *packState) error {
	entries, err := view.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read bundle directory %s: %w", dir, err)
	}
	if state.directorySuffix != "" {
		// Windows archives historically sorted by full native paths. Compare
		// directories with their separator before descending into them.
		suffix := state.directorySuffix
		slices.SortFunc(entries, func(a, b fs.DirEntry) int {
			left, right := a.Name(), b.Name()
			if a.IsDir() {
				left += suffix
			}
			if b.IsDir() {
				right += suffix
			}
			return strings.Compare(left, right)
		})
	}
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		if len(name) > maxPackPathBytes {
			return fmt.Errorf("bundle entry path %s exceeds %d bytes", name, maxPackPathBytes)
		}
		state.entries++
		if state.entries > maxPackEntries {
			return fmt.Errorf("bundle has more than %d entries", maxPackEntries)
		}
		if entry.IsDir() {
			if err := writeDir(tw, view, name, state); err != nil {
				return err
			}
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("bundle entry %s is not a regular file", name)
		}
		if err := writePackedFile(tw, view, name, entry, state); err != nil {
			return err
		}
	}
	return nil
}

func writePackedFile(tw *tar.Writer, view bundle.DirectorySnapshot, name string, entry fs.DirEntry, state *packState) (err error) {
	file, err := view.OpenListedFile(name, entry)
	if err != nil {
		return fmt.Errorf("open bundle entry %s: %w", name, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size < 0 || size > maxPackBytes || state.totalBytes > maxPackBytes-size {
		return fmt.Errorf("bundle exceeds %d bytes", maxPackBytes)
	}
	header := &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), Size: size, ModTime: time.Time{}, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	if _, err := io.Copy(tw, file); err != nil {
		return err
	}
	state.totalBytes += size
	return nil
}
