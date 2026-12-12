package bundlegen

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLifecyclePreservesResolutionAccessACL(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile(resolutionName, []byte("version: 1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	file, err := root.Open(resolutionName)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	var acl bytes.Buffer
	acl.Write(binary.LittleEndian.AppendUint32(nil, 2))
	for _, entry := range []struct {
		tag  uint16
		perm uint16
		id   uint32
	}{
		{1, 6, ^uint32(0)},               // Owner read and write.
		{2, 6, uint32(os.Geteuid() + 1)}, // Named editor read and write.
		{4, 4, ^uint32(0)},               // Owning group read only.
		{16, 6, ^uint32(0)},              // Mask allows the named editor to write.
		{32, 0, ^uint32(0)},              // Others have no access.
	} {
		acl.Write(binary.LittleEndian.AppendUint16(nil, entry.tag))
		acl.Write(binary.LittleEndian.AppendUint16(nil, entry.perm))
		acl.Write(binary.LittleEndian.AppendUint32(nil, entry.id))
	}
	const attribute = "system.posix_acl_access"
	if err := unix.Fsetxattr(int(file.Fd()), attribute, acl.Bytes(), 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			t.Skip("filesystem does not support POSIX access ACLs")
		}
		t.Fatal(err)
	}
	original, err := snapshotResolution(root, resolutionName)
	if err != nil {
		t.Fatal(err)
	}
	const staged = "staged.yaml"
	if _, err := original.stage(root, staged, []byte("version: 1 # staged\n")); err != nil {
		t.Fatal(err)
	}
	replacement, err := root.Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	got := make([]byte, acl.Len())
	n, err := unix.Fgetxattr(int(replacement.Fd()), attribute, got)
	if err != nil || !bytes.Equal(got[:n], acl.Bytes()) {
		t.Fatalf("staged manifest lost the access ACL: %v", err)
	}
}
