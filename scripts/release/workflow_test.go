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
	On struct {
		RepositoryDispatch struct{ Types []string } `yaml:"repository_dispatch"`
	}
	Jobs map[string]struct {
		If          string
		Needs       yaml.Node
		Concurrency yaml.Node
		Steps       []struct{ Name, Run, If string }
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

func TestTapPublicationRequiresHostedRelease(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the tap publication test", tool)
		}
	}

	workflow := readReleaseWorkflow(t)
	types := workflow.On.RepositoryDispatch.Types
	if len(types) != 1 || types[0] != "macos-release-uploaded" {
		t.Errorf("expected the release workflow to listen for the macOS upload, got %v", types)
	}
	tap := workflow.Jobs["update-tap"]
	var needs []string
	if err := tap.Needs.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tap.If, "github.event_name == 'repository_dispatch'") ||
		!strings.Contains(tap.If, "needs.manifest.result == 'success'") ||
		!strings.Contains(tap.If, "needs.gh-release.result == 'success'") ||
		strings.Join(needs, " ") != "manifest gh-release" {
		t.Errorf("the tap job must also run after a successful hosted release, got if %q, needs %v", tap.If, needs)
	}
	var gate string
	for _, step := range tap.Steps {
		if step.Name == "Check tap prerequisites" {
			gate = step.Run
		}
		if step.Name == "Mint tap-write token" || step.Name == "Publish formula to homebrew-tap" {
			if gate == "" || step.If != "steps.ready.outputs.publish == 'true'" {
				t.Errorf("%s must follow the readiness check and run only when ready", step.Name)
			}
		}
	}
	if gate == "" {
		t.Fatal("expected update-tap to check the hosted release before publishing")
	}

	bin := t.TempDir()
	writeReleaseFixture(t, filepath.Join(bin, "git"), `#!/bin/bash
set -eu
[[ $# == 2 && $1 == rev-parse && $2 == HEAD ]]
printf '%s\n' "$CHECKOUT_COMMIT"
`, 0o755)
	writeReleaseFixture(t, filepath.Join(bin, "curl"), `#!/bin/bash
set -eu
case "$*" in
  *"/workflows/release.yml/runs --data-urlencode event=push --data-urlencode branch=$TAG --data-urlencode head_sha=$COMMIT --data-urlencode per_page=1")
    if [[ -n "$RELEASE_JOBS" ]]; then
      printf '{"workflow_runs":[{"id":123,"run_number":17,"status":"%s"}]}\n' "$RELEASE_STATUS"
    else
      printf '{"workflow_runs":[]}\n'
    fi ;;
  *"/runs/123/jobs")
    printf '{"jobs":%s}\n' "$RELEASE_JOBS" ;;
  *) exit 1 ;;
esac
`, 0o755)
	writeReleaseFixture(t, filepath.Join(bin, "gh"), `#!/bin/bash
set -eu
[[ $# == 7 && $1 == release && $2 == view && $3 == "$TAG" ]]
[[ $4 == --repo && $5 == "$REPO" && $6 == --json && $7 == assets ]]
printf '{"assets":%s}\n' "$RELEASE_ASSETS"
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TAG", "v2.0@rc1")
	t.Setenv("COMMIT", strings.Repeat("a", 40))
	t.Setenv("REPO", "alternet-dev/wavefront")
	t.Setenv("GITHUB_RUN_NUMBER", "27")

	const successfulJobs = `[{"name":"manifest","conclusion":"success"},{"name":"gh-release","conclusion":"success"}]`
	const incompleteJobs = `[{"name":"manifest","conclusion":null},{"name":"gh-release","conclusion":null}]`
	const archive = "wavefront-bundle-v2.0@rc1-aarch64-apple-darwin.tar.gz"
	const partialAssets = `[{"name":"` + archive + `","state":"uploaded"}]`
	const completeAssets = `[{"name":"` + archive + `","state":"uploaded"},{"name":"` + archive + `.sha256","state":"uploaded"}]`
	for _, test := range []struct {
		name, event, status, jobs, assets, wantError string
		publish                                      bool
	}{
		{name: "early upload defers to hosted release", status: "in_progress", jobs: incompleteJobs, assets: completeAssets},
		{name: "hosted release picks up early upload", event: "push", assets: completeAssets, publish: true},
		{name: "hosted release precedes macOS upload", event: "push", assets: "[]"},
		{name: "late upload publishes", status: "completed", jobs: successfulJobs, assets: completeAssets, publish: true},
		{name: "prerequisites complete while run is still active", status: "in_progress", jobs: successfulJobs, assets: completeAssets, publish: true},
		{name: "partial upload", status: "completed", jobs: successfulJobs, assets: partialAssets},
		{name: "no matching run", status: "completed", wantError: "No tag-push release run"},
		{name: "failed image manifest", status: "completed", jobs: `[{"name":"manifest","conclusion":"failure"},{"name":"gh-release","conclusion":"success"}]`, wantError: "Both manifest and gh-release must succeed"},
		{name: "failed GitHub release", status: "completed", jobs: `[{"name":"manifest","conclusion":"success"},{"name":"gh-release","conclusion":"failure"}]`, wantError: "Both manifest and gh-release must succeed"},
		{name: "tag moved", status: "completed", jobs: successfulJobs, wantError: "Tag commit changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			commit := os.Getenv("COMMIT")
			if test.name == "tag moved" {
				commit = strings.Repeat("b", 40)
			}
			t.Setenv("CHECKOUT_COMMIT", commit)
			t.Setenv("RELEASE_JOBS", test.jobs)
			t.Setenv("RELEASE_STATUS", test.status)
			t.Setenv("RELEASE_ASSETS", test.assets)
			event := test.event
			if event == "" {
				event = "repository_dispatch"
			}
			t.Setenv("GITHUB_EVENT_NAME", event)
			output := filepath.Join(t.TempDir(), "github-output")
			writeReleaseFixture(t, output, "", 0o600)
			t.Setenv("GITHUB_OUTPUT", output)
			out, err := exec.Command("bash", "-c", gate).CombinedOutput()
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("expected tap publication to proceed, got %v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(string(out), test.wantError) {
				t.Fatalf("expected tap publication to fail with %q, got %v\n%s", test.wantError, err, out)
			}
			result, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			var wantOutput string
			if test.publish {
				run := "17"
				if event == "push" {
					run = "27"
				}
				wantOutput = "publish=true\ntag_push_run=" + run + "\n"
			}
			if string(result) != wantOutput {
				t.Fatalf("expected output %q, got %q\n%s", wantOutput, result, out)
			}
		})
	}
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
[[ "$*" == "--get https://api.github.com/repos/$REPO/actions/workflows/release.yml/runs --data-urlencode event=push --data-urlencode branch=$INSTALLED_TAG --data-urlencode per_page=1" ]]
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
			`/wavefront-bundle-` + tag + `-aarch64-apple-darwin.tar.gz"` + "\n"
	}

	for _, test := range []struct {
		name, installed, candidate, installedRun, candidateRun string
		legacyRuns, wantError                                  string
		maintainerEdit, push                                   bool
	}{
		{name: "first publication", candidate: "v0.9.0", candidateRun: "17", push: true},
		{name: "older upload cannot replace the legacy formula", installed: "v0.10.0", candidate: "v0.9.1", candidateRun: "17",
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
		{name: "first upload from an earlier tag push arrived late", installed: "v0.9.1", installedRun: "18", candidate: "v0.10.0", candidateRun: "17"},
		{name: "maintainer edit preserves the stale upload guard", installed: "v0.9.1", installedRun: "18", candidate: "v0.10.0", candidateRun: "17", maintainerEdit: true},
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
		t.Fatal("the hosted workflow must build and package the CLI with the shared script")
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
