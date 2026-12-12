package bundle

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"testing"
)

func TestDirectoryReplacementSkipsProbingReservedBackup(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	stage := StagingDirectoryPrefix + "reserved"
	if err := os.Mkdir(filepath.Join(dir, stage), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := StageReplacement(root, stage, TemporaryEntryPrefix+"layer"); err != nil {
		t.Fatal(err)
	}
	backup := path.Join(stage, PreviousLayerDirectory)
	source := directorySource{FS: replacementProbeFS{ReadLinkFS: os.DirFS(dir).(fs.ReadLinkFS), backup: backup, t: t}}
	if pending, err := pendingDirectoryReplacement(source); err != nil || pending != nil {
		t.Errorf("reserved replacement = %+v, %v, want no replacement", pending, err)
	}
}

type replacementProbeFS struct {
	fs.ReadLinkFS
	backup string
	t      *testing.T
}

func (s replacementProbeFS) Lstat(name string) (fs.FileInfo, error) {
	if name == s.backup {
		s.t.Errorf("replacement recovery inspected the backup of a reserved version")
	}
	return s.ReadLinkFS.Lstat(name)
}
