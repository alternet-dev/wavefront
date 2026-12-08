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
		If       string
		RunsOn   string `yaml:"runs-on"`
		Needs    yaml.Node
		Strategy struct {
			Matrix struct {
				Include []struct{ Runner, Platform, Goos, Target string }
			}
		}
		Steps []struct {
			Name, Run, If string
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
	if !ok || push.Decode(&trigger) != nil || strings.Join(trigger.Tags, " ") != "v*" {
		t.Error("expected release workflow to run on v* tag pushes")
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
	for _, name := range []string{"build", "build-binaries", "gh-release"} {
		if workflow.Jobs[name].If != "github.event_name == 'push'" {
			t.Errorf("%s must run only on a tag push", name)
		}
	}
	release := workflow.Jobs["gh-release"]
	var needs []string
	if err := release.Needs.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	if strings.Join(needs, " ") != "manifest build-binaries" {
		t.Errorf("GitHub Release must depend only on the hosted builds, got %v", needs)
	}
	for _, step := range release.Steps {
		if step.Name == "Create or update release" {
			if !strings.Contains(step.Run, "The maintainer attaches the Apple Silicon macOS CLI") ||
				!strings.Contains(step.Run, ">> /tmp/release-notes.md") {
				t.Error("expected the release notes to announce the separate macOS attachment")
			}
			return
		}
	}
	t.Fatal("expected the workflow to publish the GitHub Release")
}

func TestTapPublicationRequiresHostedRelease(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the tap publication test", tool)
		}
	}

	workflow := readReleaseWorkflow(t)
	var dispatch struct{ Types []string }
	dispatchNode := workflow.On["repository_dispatch"]
	if err := dispatchNode.Decode(&dispatch); err != nil {
		t.Fatal(err)
	}
	types := dispatch.Types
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
		if step.Name == "Publish formula to homebrew-tap" &&
			(strings.Contains(step.Run, "Wavefront-Release-Run") || strings.Contains(step.Run, "api.github.com")) {
			t.Error("tap publication must work with existing formulas and no release-run history")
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
      printf '{"workflow_runs":[{"id":123,"status":"%s"}]}\n' "$RELEASE_STATUS"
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
				wantOutput = "publish=true\n"
			}
			if string(result) != wantOutput {
				t.Fatalf("expected output %q, got %q\n%s", wantOutput, result, out)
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
