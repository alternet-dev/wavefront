// Package release_test pins the output of render-homebrew-formula.sh against
// a checked-in fixture. The script is the source of truth for the formula
// shape; when it changes, regenerate the fixture and commit both. The test
// is fully offline: a curl fixture serves the release checksums.
package release_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderHomebrewFormulaMatchesGolden(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available; skipping render-homebrew-formula.sh golden test")
	}

	script, err := filepath.Abs("render-homebrew-formula.sh")
	if err != nil {
		t.Fatalf("resolve script path: %v", err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("stat script: %v", err)
	}

	bin := t.TempDir()
	writeReleaseFixture(t, filepath.Join(bin, "curl"), `#!/bin/bash
case "$*" in
  *"https://github.com/alternet-dev/wavefront/releases/download/v0.5.0/wavefront-bundle-v0.5.0-aarch64-apple-darwin.tar.gz.sha256")
    printf '%s  darwin-arm64.tar.gz\n' '`+strings.Repeat("a", 64)+`' ;;
  *"https://github.com/alternet-dev/wavefront/releases/download/v0.5.0/wavefront-bundle-v0.5.0-x86_64-unknown-linux-gnu.tar.gz.sha256")
    printf '%s  dist/linux-amd64.tar.gz\n' '`+strings.Repeat("c", 64)+`' ;;
  *"https://github.com/alternet-dev/wavefront/releases/download/v0.5.0/wavefront-bundle-v0.5.0-aarch64-unknown-linux-gnu.tar.gz.sha256")
    printf '%s  dist/linux-arm64.tar.gz\n' '`+strings.Repeat("d", 64)+`' ;;
  *) printf 'Unexpected checksum request: %s\n' "$*" >&2; exit 1 ;;
esac
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WAVEFRONT_SHA_OVERRIDE_AARCH64_APPLE_DARWIN", "")
	t.Setenv("WAVEFRONT_SHA_OVERRIDE_X86_64_UNKNOWN_LINUX_GNU", "")
	t.Setenv("WAVEFRONT_SHA_OVERRIDE_AARCH64_UNKNOWN_LINUX_GNU", "")

	cmd := exec.Command("bash", script, "v0.5.0", "alternet-dev/wavefront", strings.Repeat("b", 40))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("run script: %v; stderr=%s", err, stderr.String())
	}

	goldenPath := filepath.Join("testdata", "expected-formula.rb")
	golden, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden file %s: %v", goldenPath, err)
	}

	got := stdout.Bytes()
	if !bytes.Equal(got, golden) {
		t.Fatalf(
			"render-homebrew-formula.sh output does not match %s.\n"+
				"--- got ---\n%s\n--- want ---\n%s\n",
			goldenPath, got, golden,
		)
	}
}

func TestRenderHomebrewFormulaRequiresArgs(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available; skipping render-homebrew-formula.sh arg-validation test")
	}

	script, err := filepath.Abs("render-homebrew-formula.sh")
	if err != nil {
		t.Fatalf("resolve script path: %v", err)
	}
	// Zero args -> script should exit non-zero with the `set -u` /
	// `${1:?...}` error for the missing ref-name.
	cmd := exec.Command("bash", script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit with no args; stderr=%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "ref name required") {
		t.Fatalf("expected stderr to mention 'ref name required'; got: %s", stderr.String())
	}
}
