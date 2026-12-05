package release_test

import (
	"debug/macho"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadMacOSRelease(t *testing.T) {
	for _, tool := range []string{"bash", "git", "go", "shasum", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the release script test", tool)
		}
	}

	script, err := filepath.Abs("upload-macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	const tag = "v2.0@rc1"
	const stage = "wavefront-bundle-" + tag + "-aarch64-apple-darwin"
	const archive = stage + ".tar.gz"

	workingDir := t.TempDir()
	repo := filepath.Join(workingDir, "source")
	remote := filepath.Join(workingDir, "remote.git")
	bin := filepath.Join(workingDir, "bin")
	downloads := filepath.Join(workingDir, "downloads")
	dispatch := filepath.Join(workingDir, "dispatch")
	for _, dir := range []string{remote, bin, downloads} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeCLISource(t, repo)

	runReleaseCommand(t, remote, "git", "init", "--quiet", "--bare", "--template=")
	runReleaseCommand(t, repo, "git", "init", "--quiet", "--template=")
	runReleaseCommand(t, repo, "git", "config", "user.name", "Release Test")
	runReleaseCommand(t, repo, "git", "config", "user.email", "release@example.com")
	runReleaseCommand(t, repo, "git", "config", "commit.gpgSign", "false")
	runReleaseCommand(t, repo, "git", "add", ".")
	runReleaseCommand(t, repo, "git", "commit", "--quiet", "-m", "Release fixture")
	runReleaseCommand(t, repo, "git", "tag", "-a", tag, "-m", "Release fixture")
	runReleaseCommand(t, repo, "git", "config", "url."+remote+".insteadOf", "https://github.com/alternet-dev/wavefront.git")

	// The upload stub checks the destination and captures both files. The build,
	// archive, and checksum use the same tools as the real upload.
	writeReleaseFixture(t, filepath.Join(bin, "uname"), "#!/bin/sh\nprintf 'Darwin\\n'\n", 0o755)
	writeReleaseFixture(t, filepath.Join(bin, "gh"), `#!/bin/bash
set -eu
if [[ $1 == release && $2 == view ]]; then
  [[ $# == 9 && $3 == "$RELEASE_TEST_TAG" && $4 == --repo && $5 == alternet-dev/wavefront ]]
  [[ $6 == --json && $7 == assets && $8 == --jq ]]
  for asset in "$RELEASE_TEST_ARCHIVE" "$RELEASE_TEST_ARCHIVE.sha256"; do
    if [[ -f "$RELEASE_TEST_DOWNLOADS/$asset" ]]; then
      printf '%s\n' "$asset"
    fi
  done
  exit 0
fi
if [[ $1 == api ]]; then
  [[ $# == 8 && $2 == repos/alternet-dev/wavefront/dispatches ]]
  [[ $3 == -f && $4 == event_type=macos-release-uploaded ]]
  [[ $5 == -f && $6 == "client_payload[tag]=$RELEASE_TEST_TAG" ]]
  [[ $7 == -f && $8 == "client_payload[commit]=$RELEASE_TEST_COMMIT" ]]
  [[ -f "$RELEASE_TEST_DOWNLOADS/$RELEASE_TEST_ARCHIVE" ]]
  [[ -f "$RELEASE_TEST_DOWNLOADS/$RELEASE_TEST_ARCHIVE.sha256" ]]
  if [[ ${RELEASE_TEST_DISPATCH_FAILURE:-} == 1 ]]; then
    exit 1
  fi
  touch "$RELEASE_TEST_DISPATCH"
  exit 0
fi
[[ $# == 7 && $1 == release && $2 == upload && $3 == "$RELEASE_TEST_TAG" ]]
[[ $6 == --repo && $7 == alternet-dev/wavefront ]]
[[ ! -e "$RELEASE_TEST_DOWNLOADS/$RELEASE_TEST_ARCHIVE" ]]
[[ ! -e "$RELEASE_TEST_DOWNLOADS/$RELEASE_TEST_ARCHIVE.sha256" ]]
if [[ ${RELEASE_TEST_PARTIAL_UPLOAD:-} == 1 ]]; then
  cp "$4" "$RELEASE_TEST_DOWNLOADS/"
  exit 1
fi
cp "$4" "$5" "$RELEASE_TEST_DOWNLOADS/"
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", workingDir)
	t.Setenv("RELEASE_TEST_TAG", tag)
	t.Setenv("RELEASE_TEST_DOWNLOADS", downloads)
	t.Setenv("RELEASE_TEST_ARCHIVE", archive)
	t.Setenv("RELEASE_TEST_DISPATCH", dispatch)

	assertRefused := func(want string) {
		t.Helper()
		cmd := exec.Command("bash", script, tag)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("expected refusal containing %q, got %v\n%s", want, err, out)
		}
		assets, err := os.ReadDir(downloads)
		if err != nil || len(assets) != 0 {
			t.Fatalf("expected no uploaded assets, got %v (%v)", assets, err)
		}
	}

	assertRefused("not pushed")
	runReleaseCommand(t, repo, "git", "push", "--quiet", remote, "refs/tags/"+tag)

	dirtyFile := filepath.Join(repo, "README.md")
	writeReleaseFixture(t, dirtyFile, "local edit\n", 0o644)
	assertRefused("working tree is dirty")
	runReleaseCommand(t, repo, "git", "restore", "README.md")
	dirtyFile = filepath.Join(repo, "untracked.txt")
	writeReleaseFixture(t, dirtyFile, "untracked\n", 0o644)
	assertRefused("working tree is dirty")
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}

	runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "Post-release commit")
	assertRefused("HEAD does not match")
	runReleaseCommand(t, repo, "git", "tag", "-fa", tag, "-m", "Local tag moved")
	assertRefused("pushed tag points to")
	runReleaseCommand(t, repo, "git", "fetch", "--quiet", "--force", remote, "tag", tag)
	runReleaseCommand(t, repo, "git", "switch", "--quiet", "--detach", tag)
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repo
	commit, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELEASE_TEST_COMMIT", strings.TrimSpace(string(commit)))

	t.Setenv("RELEASE_TEST_DISPATCH_FAILURE", "1")
	cmd = exec.Command("bash", script, tag)
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Homebrew notification failed") {
		t.Errorf("expected a successful upload with a notification warning, got %v\n%s", err, out)
	}
	if _, err := os.Stat(dispatch); !os.IsNotExist(err) {
		t.Fatalf("expected no successful tap notification, got %v", err)
	}
	t.Setenv("RELEASE_TEST_DISPATCH_FAILURE", "0")
	t.Run("retry notification without building or uploading", func(t *testing.T) {
		noBuild := t.TempDir()
		writeReleaseFixture(t, filepath.Join(noBuild, "go"), "#!/bin/sh\nexit 1\n", 0o755)
		t.Setenv("PATH", noBuild+string(os.PathListSeparator)+os.Getenv("PATH"))
		runReleaseCommand(t, repo, "bash", script, tag)
	})
	if err := os.Remove(dispatch); err != nil {
		t.Fatalf("expected a tap notification after both uploads: %v", err)
	}
	runReleaseCommand(t, downloads, "shasum", "-a", "256", "-c", archive+".sha256")
	runReleaseCommand(t, downloads, "tar", "-xzf", archive)
	for _, file := range []string{"README.md", "LICENSE-MIT", "LICENSE-APACHE"} {
		if _, err := os.Stat(filepath.Join(downloads, stage, file)); err != nil {
			t.Fatal(err)
		}
	}
	binary, err := macho.Open(filepath.Join(downloads, stage, "wavefront-bundle"))
	if err != nil {
		t.Fatal(err)
	}
	defer binary.Close()
	if binary.Cpu != macho.CpuArm64 {
		t.Fatalf("expected ARM64 Mach-O binary, got %s", binary.Cpu)
	}

	// A partial upload must leave the matching local files available for retry.
	for _, asset := range []string{archive, archive + ".sha256"} {
		if err := os.Remove(filepath.Join(downloads, asset)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("RELEASE_TEST_PARTIAL_UPLOAD", "1")
	cmd = exec.Command("bash", script, tag)
	cmd.Dir = repo
	out, err = cmd.CombinedOutput()
	const recoveryMessage = "Upload failed. Release files are in "
	_, recoveryDir, found := strings.Cut(strings.TrimSpace(string(out)), recoveryMessage)
	if err == nil || !found {
		t.Fatalf("expected the script to report its recovery directory, got %v\n%s", err, out)
	}
	if _, err := os.Stat(dispatch); !os.IsNotExist(err) {
		t.Fatalf("expected no tap notification after a partial upload, got %v", err)
	}
	runReleaseCommand(t, recoveryDir, "shasum", "-a", "256", "-c", archive+".sha256")
}

func writeCLISource(t *testing.T, repo string) {
	t.Helper()
	for _, dir := range []string{"cmd/wavefront-bundle", "scripts/release"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"README.md":                    "release notes\n",
		"LICENSE-MIT":                  "MIT\n",
		"LICENSE-APACHE":               "Apache\n",
		"go.mod":                       "module example.com/wavefront\n\ngo 1.25.0\n",
		"cmd/wavefront-bundle/main.go": "package main\n\nfunc main() {}\n",
	} {
		writeReleaseFixture(t, filepath.Join(repo, name), body, 0o644)
	}
	data, err := os.ReadFile("package-cli.sh")
	if err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, filepath.Join(repo, "scripts", "release", "package-cli.sh"), string(data), 0o644)
}

func runReleaseCommand(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

func writeReleaseFixture(t *testing.T, name, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}
