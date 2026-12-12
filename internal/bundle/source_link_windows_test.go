package bundle

import (
	"path/filepath"
	"testing"
)

func TestManifestLinkAtShareRoot(t *testing.T) {
	const share = "\\\\server\\share"
	ancestor := filepath.Dir(filepath.Join(share, "routes.yaml"))
	if !sameManifestDir(share, ancestor) {
		t.Errorf("manifest ancestor %q should match share root %q", ancestor, share)
	}
	if sameManifestDir(share, filepath.Dir("\\\\server\\other\\routes.yaml")) {
		t.Error("manifest ancestor on another share matched the bundle root")
	}
}
