package release_test

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type releaseWorkflow struct {
	On   map[string]yaml.Node
	Jobs map[string]struct {
		If          string
		RunsOn      string `yaml:"runs-on"`
		Needs       yaml.Node
		Concurrency yaml.Node
		Strategy    struct {
			Matrix struct {
				Include []struct{ Runner, Platform, Goos, Target string }
			}
		}
		Steps []struct {
			Name, Run string
			Env       map[string]string
		}
	}
}

func readReleaseWorkflow(t *testing.T) releaseWorkflow {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow releaseWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func TestReleasePublishesOnLinux(t *testing.T) {
	workflow := readReleaseWorkflow(t)
	push, ok := workflow.On["push"]
	var trigger struct{ Tags []string }
	if !ok || len(workflow.On) != 1 || push.Decode(&trigger) != nil || strings.Join(trigger.Tags, " ") != "v*" {
		t.Error("expected tag pushes to be the only release trigger")
	}
	for name, job := range workflow.Jobs {
		if job.RunsOn == "${{ matrix.runner }}" {
			if len(job.Strategy.Matrix.Include) == 0 {
				t.Errorf("%s has no matrix runners", name)
			}
			for _, entry := range job.Strategy.Matrix.Include {
				if !strings.HasPrefix(entry.Runner, "ubuntu-") {
					t.Errorf("%s uses a non-Linux runner: %q", name, entry.Runner)
				}
				if entry.Target != "" && (entry.Goos != "linux" || !strings.HasSuffix(entry.Target, "-linux-gnu")) {
					t.Errorf("%s publishes a non-Linux binary: %q", name, entry.Target)
				}
				if entry.Platform != "" && !strings.HasPrefix(entry.Platform, "linux/") {
					t.Errorf("%s publishes a non-Linux image: %q", name, entry.Platform)
				}
			}
		} else if !strings.HasPrefix(job.RunsOn, "ubuntu-") {
			t.Errorf("%s uses a non-Linux runner: %q", name, job.RunsOn)
		}
	}
	for _, step := range workflow.Jobs["gh-release"].Steps {
		if strings.Contains(step.Run, "upload-macos") {
			t.Errorf("%s refers to the retired macOS upload", step.Name)
		}
	}
	if _, err := os.Stat("upload-macos.sh"); !os.IsNotExist(err) {
		t.Errorf("expected the macOS upload script to be absent, got %v", err)
	}
}

func TestTapPublicationRequiresHostedRelease(t *testing.T) {
	tap := readReleaseWorkflow(t).Jobs["update-tap"]
	var needs []string
	if err := tap.Needs.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	if strings.Join(needs, " ") != "manifest gh-release" || tap.If != "" {
		t.Errorf("expected tap publication after the image and Linux assets publish, got if %q, needs %v", tap.If, needs)
	}
	for _, step := range tap.Steps {
		if step.Name == "Publish formula to homebrew-tap" {
			if step.Env["TAG_PUSH_RUN"] != "${{ github.run_number }}" {
				t.Errorf("expected the tap to record the tag-push run directly, got %q", step.Env["TAG_PUSH_RUN"])
			}
			return
		}
	}
	t.Fatal("expected update-tap to publish the formula")
}

func TestTapPublicationFollowsTagPushOrder(t *testing.T) {
	tap := readReleaseWorkflow(t).Jobs["update-tap"]
	t.Run("shared queue", func(t *testing.T) {
		var queue struct{ Group, Queue string }
		if err := tap.Concurrency.Decode(&queue); err != nil {
			t.Fatalf("expected one tap publication queue for every tag: %v", err)
		}
		if queue.Group == "" || strings.Contains(queue.Group, "${{") || queue.Queue != "max" {
			t.Fatalf("expected one tap publication queue for every tag, got %+v", queue)
		}
	})

	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to run the tap publication step", tool)
		}
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is required to run the tap publication step")
	}
	var publish string
	for _, step := range tap.Steps {
		if step.Name == "Publish formula to homebrew-tap" {
			publish = step.Run
		}
	}
	if publish == "" {
		t.Fatal("expected the workflow to publish the tap formula")
	}

	bin := t.TempDir()
	writeReleaseFixture(t, filepath.Join(bin, "git"), `#!/bin/bash
set -eu
exec "$REAL_GIT" \
  -c "url.$TAP_FIXTURE.insteadOf=https://github.com/alternet-dev/homebrew-tap.git" \
  -c "url.$TAP_FIXTURE.insteadOf=https://x-access-token:${GH_TOKEN}@github.com/alternet-dev/homebrew-tap.git" \
  "$@"
`, 0o755)
	writeReleaseFixture(t, filepath.Join(bin, "curl"), `#!/bin/bash
set -eu
[[ -n "$LEGACY_RUNS" ]]
[[ "$*" == "-fsS --get https://api.github.com/repos/$REPO/actions/workflows/release.yml/runs --data-urlencode event=push --data-urlencode branch=$INSTALLED_TAG --data-urlencode per_page=1" ]] || exit 1
printf '%s\n' "$LEGACY_RUNS"
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GH_TOKEN", "fixture")
	t.Setenv("APP_SLUG", "fixture")
	t.Setenv("BOT_USER_ID", "123")
	const repo = "alternet-dev/wavefront"
	t.Setenv("REPO", repo)
	formula := func(tag string) string {
		return `      url "https://github.com/` + repo + `/releases/download/` + tag +
			`/wavefront-bundle-` + tag + `-aarch64-unknown-linux-gnu.tar.gz"` + "\n"
	}

	for _, test := range []struct {
		name, installed, candidate, installedRun, candidateRun string
		legacyRuns, wantError                                  string
		maintainerEdit, push                                   bool
	}{
		{name: "first publication", candidate: "v0.9.0", candidateRun: "17", push: true},
		{name: "older tag push cannot replace the legacy formula", installed: "v0.10.0", candidate: "v0.9.1", candidateRun: "17",
			legacyRuns: `{"total_count":1,"workflow_runs":[{"run_number":18}]}`},
		{name: "later maintenance release can replace the legacy formula", installed: "v0.10.0@rc1", candidate: "v0.9.1", candidateRun: "19",
			legacyRuns: `{"total_count":1,"workflow_runs":[{"run_number":18}]}`, push: true},
		{name: "retry preserves legacy formula edits", installed: "v0.10.0", candidate: "v0.10.0", candidateRun: "18",
			legacyRuns: `{"total_count":1,"workflow_runs":[{"run_number":18}]}`, maintainerEdit: true},
		{name: "missing legacy run leaves the tap unchanged", installed: "v0.10.0", candidate: "v0.9.1", candidateRun: "17",
			legacyRuns: `{"total_count":0,"workflow_runs":[]}`, wantError: "Could not identify a single tag-push release run"},
		{name: "ambiguous legacy run leaves the tap unchanged", installed: "v0.10.0", candidate: "v0.9.1", candidateRun: "17",
			legacyRuns: `{"total_count":2,"workflow_runs":[{"run_number":16}]}`, wantError: "Could not identify a single tag-push release run"},
		{name: "maintenance tag pushed later", installed: "v0.10.0", installedRun: "17", candidate: "v0.9.1", candidateRun: "18", push: true},
		{name: "earlier tag push finished late", installed: "v0.9.1", installedRun: "18", candidate: "v0.10.0", candidateRun: "17"},
		{name: "maintainer edit preserves the tag order guard", installed: "v0.9.1", installedRun: "18", candidate: "v0.10.0", candidateRun: "17", maintainerEdit: true},
		{name: "retry preserves maintainer edits", installed: "v0.10.0", installedRun: "17", candidate: "v0.10.0", candidateRun: "17", maintainerEdit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			remote := t.TempDir()
			t.Setenv("TAP_FIXTURE", remote)
			runReleaseCommand(t, remote, realGit, "init", "-b", "main")
			runReleaseCommand(t, remote, realGit, "config", "receive.denyCurrentBranch", "updateInstead")
			formulaPath := filepath.Join(remote, "Formula", "wavefront-bundle.rb")
			var installed string
			if test.installed != "" {
				if err := os.Mkdir(filepath.Dir(formulaPath), 0o755); err != nil {
					t.Fatal(err)
				}
				installed = formula(test.installed) + "# Initial checksums\n"
				writeReleaseFixture(t, formulaPath, installed, 0o644)
				runReleaseCommand(t, remote, realGit, "add", "Formula/wavefront-bundle.rb")
			}
			commit := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "--allow-empty", "-m", "Initialize tap fixture"}
			if test.installedRun != "" {
				commit = append(commit, "-m", "Wavefront-Release-Run: "+test.installedRun)
			}
			runReleaseCommand(t, remote, realGit, commit...)
			if test.maintainerEdit {
				installed += "# Maintainer edit\n"
				writeReleaseFixture(t, formulaPath, installed, 0o644)
				runReleaseCommand(t, remote, realGit, "-c", "user.name=Maintainer", "-c", "user.email=maintainer@example.com",
					"commit", "-am", "Edit formula")
			}
			headBefore, err := exec.Command(realGit, "-C", remote, "rev-parse", "HEAD").Output()
			if err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			rendered := filepath.Join(dir, "rendered")
			if err := os.Mkdir(rendered, 0o755); err != nil {
				t.Fatal(err)
			}
			candidate := formula(test.candidate)
			writeReleaseFixture(t, filepath.Join(rendered, "wavefront-bundle.rb"), candidate, 0o644)
			t.Setenv("TAG", test.candidate)
			t.Setenv("TAG_PUSH_RUN", test.candidateRun)
			t.Setenv("INSTALLED_TAG", test.installed)
			t.Setenv("LEGACY_RUNS", test.legacyRuns)
			cmd := exec.Command("bash", "-c", publish)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			switch {
			case test.wantError == "" && err != nil:
				t.Errorf("publish formula failed: %v\n%s", err, out)
			case test.wantError != "" && (err == nil || !strings.Contains(string(out), test.wantError)):
				t.Errorf("expected publication to fail with %q, got %v\n%s", test.wantError, err, out)
			}
			want := candidate
			if !test.push {
				want = installed
			}
			got, err := os.ReadFile(formulaPath)
			if err != nil || string(got) != want {
				t.Errorf("expected published formula %q, got %q (%v)", want, got, err)
			}
			if test.push {
				recordedRun, err := exec.Command(realGit, "-C", remote, "log", "-1",
					"--format=%(trailers:key=Wavefront-Release-Run,valueonly)").Output()
				if err != nil || strings.TrimSpace(string(recordedRun)) != test.candidateRun {
					t.Errorf("expected the tap to record tag-push run %s, got %q (%v)", test.candidateRun, recordedRun, err)
				}
			} else {
				head, err := exec.Command(realGit, "-C", remote, "rev-parse", "HEAD").Output()
				if err != nil || string(head) != string(headBefore) {
					t.Errorf("expected publication to leave tap HEAD at %s, got %s (%v)", headBefore, head, err)
				}
			}
			remoteURL, err := exec.Command(realGit, "-C", filepath.Join(dir, "tap"), "config", "--local", "--get", "remote.origin.url").Output()
			if err != nil || strings.TrimSpace(string(remoteURL)) != "https://github.com/alternet-dev/homebrew-tap.git" {
				t.Error("expected the saved tap remote URL to contain no credentials")
			}
		})
	}
}

func TestPackageLinuxRelease(t *testing.T) {
	for _, tool := range []string{"bash", "go", "shasum", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to package the Linux release", tool)
		}
	}

	var packageStep string
	for _, step := range readReleaseWorkflow(t).Jobs["build-binaries"].Steps {
		if step.Name == "Build and package CLI" {
			packageStep = step.Run
		}
	}
	if !strings.Contains(packageStep, "scripts/release/package-cli.sh") {
		t.Fatal("the hosted workflow must use the Linux CLI packaging script")
	}

	repo := t.TempDir()
	writeCLISource(t, repo)
	const tag = "v2.0@rc1"
	const target = "x86_64-unknown-linux-gnu"
	const stage = "wavefront-bundle-" + tag + "-" + target
	const archive = stage + ".tar.gz"
	t.Setenv("REF_NAME", tag)
	t.Setenv("TARGET", target)
	t.Setenv("GOOS", "linux")
	t.Setenv("GOARCH", "amd64")
	runReleaseCommand(t, repo, "bash", "-c", packageStep)

	clean := t.TempDir()
	dist := filepath.Join(clean, "dist")
	if err := os.Mkdir(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{archive, archive + ".sha256"} {
		data, err := os.ReadFile(filepath.Join(repo, "dist", name))
		if err != nil {
			t.Fatal(err)
		}
		writeReleaseFixture(t, filepath.Join(dist, name), string(data), 0o644)
	}
	runReleaseCommand(t, clean, "shasum", "-a", "256", "-c", "dist/"+archive+".sha256")
	runReleaseCommand(t, dist, "tar", "-xzf", archive)
	for _, file := range []string{"README.md", "LICENSE-MIT", "LICENSE-APACHE"} {
		if _, err := os.Stat(filepath.Join(dist, stage, file)); err != nil {
			t.Fatal(err)
		}
	}
	binary, err := elf.Open(filepath.Join(dist, stage, "wavefront-bundle"))
	if err != nil {
		t.Fatal(err)
	}
	defer binary.Close()
	if binary.Machine != elf.EM_X86_64 {
		t.Fatalf("expected x86-64 ELF binary, got %s", binary.Machine)
	}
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
