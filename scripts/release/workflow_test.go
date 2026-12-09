package release_test

import (
	"debug/elf"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const workflowsDir = "../../.github/workflows"

type releaseWorkflow struct {
	On   yaml.Node
	Jobs map[string]struct {
		RunsOn   yaml.Node `yaml:"runs-on"`
		Needs    yaml.Node
		If       string
		Strategy struct{ Matrix yaml.Node }
		Steps    []struct {
			Name, ID, Run, If, Uses string
			Env                     map[string]string
		}
		Concurrency struct {
			Group, Queue     string
			CancelInProgress bool `yaml:"cancel-in-progress"`
		}
	}
}

func readWorkflow(t *testing.T, name string) releaseWorkflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workflowsDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var workflow releaseWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func TestWorkflowsUseLinuxRunners(t *testing.T) {
	files, err := os.ReadDir(workflowsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		ext := filepath.Ext(file.Name())
		if file.IsDir() || (ext != ".yml" && ext != ".yaml") {
			continue
		}
		for name, job := range readWorkflow(t, file.Name()).Jobs {
			if hasNonLinuxLabel(&job.RunsOn) || hasNonLinuxLabel(&job.Strategy.Matrix) {
				t.Errorf("%s: job %s uses a macOS or Windows runner", file.Name(), name)
			}
		}
	}
}

var nonLinuxLabel = regexp.MustCompile(`(?i)^(macos|windows)(-|$)`)

func hasNonLinuxLabel(node *yaml.Node) bool {
	switch node.Kind {
	case yaml.ScalarNode:
		return nonLinuxLabel.MatchString(node.Value)
	case yaml.MappingNode:
		for i := 1; i < len(node.Content); i += 2 {
			if hasNonLinuxLabel(node.Content[i]) {
				return true
			}
		}
	case yaml.AliasNode:
		return hasNonLinuxLabel(node.Alias)
	default:
		for _, child := range node.Content {
			if hasNonLinuxLabel(child) {
				return true
			}
		}
	}
	return false
}

func TestReleasePublishesOnLinux(t *testing.T) {
	workflow := readWorkflow(t, "release.yml")
	var events map[string]yaml.Node
	if err := workflow.On.Decode(&events); err != nil {
		t.Fatal(err)
	}
	push, ok := events["push"]
	var trigger struct{ Tags []string }
	if !ok || push.Decode(&trigger) != nil || !slices.Equal(trigger.Tags, []string{"v*"}) {
		t.Error("expected release workflow to run on v* tag pushes")
	}
	if len(events) != 1 {
		t.Error("expected tag pushes to be the only release trigger")
	}

	matrixNode := workflow.Jobs["build-binaries"].Strategy.Matrix
	var matrix struct {
		Include []struct{ Goos, Target string }
	}
	if err := matrixNode.Decode(&matrix); err != nil {
		t.Fatal(err)
	}
	var targets []string
	for _, entry := range matrix.Include {
		targets = append(targets, entry.Target)
		if entry.Goos != "linux" {
			t.Errorf("unexpected OS %q for release target %q", entry.Goos, entry.Target)
		}
	}
	slices.Sort(targets)
	if !slices.Equal(targets, []string{"aarch64-unknown-linux-gnu", "x86_64-unknown-linux-gnu"}) {
		t.Errorf("expected only the two Linux CLI release targets, got %v", targets)
	}

	release := workflow.Jobs["gh-release"]
	var needs []string
	if err := release.Needs.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(needs, []string{"manifest", "build-binaries"}) {
		t.Errorf("GitHub Release must depend on the image and Linux CLI builds, got %v", needs)
	}
	for _, step := range release.Steps {
		if step.Name == "Create or update release" {
			if !strings.Contains(step.Run, "#build-the-cli-on-macos") {
				t.Error("expected release notes to link to the tagged macOS source build instructions")
			}
			return
		}
	}
	t.Fatal("expected the workflow to publish the GitHub Release")
}

func TestTapPublicationRequiresHostedRelease(t *testing.T) {
	tap := readWorkflow(t, "release.yml").Jobs["update-tap"]
	var needs []string
	if err := tap.Needs.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	if tap.If != "" || !slices.Equal(needs, []string{"manifest", "gh-release"}) {
		t.Errorf("tap publication must follow successful image and GitHub release jobs, got needs %v with if %q", needs, tap.If)
	}
	for _, step := range tap.Steps {
		if step.Name == "Render formula from release artifacts" {
			if !strings.Contains(step.Run, "git rev-parse HEAD") {
				t.Error("expected the tap job to render the formula with the checked-out tag commit")
			}
			return
		}
	}
	t.Fatal("expected the workflow to render a Homebrew formula")
}

func TestTapPublicationIsSerializedAcrossTags(t *testing.T) {
	tap := readWorkflow(t, "release.yml").Jobs["update-tap"]
	if tap.Concurrency.Group != "homebrew-wavefront-bundle" ||
		tap.Concurrency.Queue != "max" || tap.Concurrency.CancelInProgress {
		t.Errorf("expected one shared queue for all formula updates, got %+v", tap.Concurrency)
	}
}

func TestTapVersionUsesTagName(t *testing.T) {
	tap := readWorkflow(t, "release.yml").Jobs["update-tap"]
	for _, step := range tap.Steps {
		if step.ID == "tap-version" {
			if got, want := step.Env["TAG"], "${{ github.ref_name }}"; got != want {
				t.Errorf("tap version check TAG = %q, want %q", got, want)
			}
			return
		}
	}
	t.Fatal("expected the workflow to check whether the tag advances the tap")
}

func TestTapPublicationOnlyAdvancesStableVersions(t *testing.T) {
	tap := readWorkflow(t, "release.yml").Jobs["update-tap"]
	renderer, err := filepath.Abs("render-homebrew-formula.sh")
	if err != nil {
		t.Fatal(err)
	}
	const explicitFormula = "  version \"0.10.0\"\n"
	const prereleaseFormula = "  version \"0.10.0-rc.1\"\n"
	const legacyMacURL = `  url "https://github.com/alternet-dev/wavefront/releases/download/v0.10.0/wavefront-bundle-v0.10.0-aarch64-apple-darwin.tar.gz"`
	const legacyLinuxURL = `  url "https://github.com/alternet-dev/wavefront/releases/download/v0.10.0/wavefront-bundle-v0.10.0-x86_64-unknown-linux-gnu.tar.gz"`
	const legacyFormula = legacyMacURL + "\n" + legacyLinuxURL + "\n"
	const legacySingleQuotedURL = `  url 'https://github.com/alternet-dev/wavefront/releases/download/v0.10.0/wavefront-bundle-v0.10.0-x86_64-unknown-linux-gnu.tar.gz'`
	for _, tc := range []struct {
		name, tag, formula, skipLog, errorLog string
		failSort                              bool
	}{
		{name: "newer stable", tag: "v0.11.0", formula: explicitFormula},
		{name: "older stable", tag: "v0.9.9", formula: explicitFormula, skipLog: "is already at 0.10.0"},
		{name: "same stable", tag: "v0.10.0", formula: explicitFormula, skipLog: "is already at 0.10.0"},
		{name: "release candidate", tag: "v0.11.0-rc.1", formula: explicitFormula, skipLog: "is not a stable release"},
		{name: "incomplete tag on an empty tap", tag: "v1.2", skipLog: "is not a stable release"},
		{name: "same stable with tag build metadata", tag: "v0.10.0+build.2", formula: explicitFormula, skipLog: "is already at 0.10.0"},
		{name: "same stable with formula build metadata", tag: "v0.10.0", formula: "  version \"0.10.0+build.1\"\n", skipLog: "is already at 0.10.0+build.1"},
		{name: "newer stable with build metadata", tag: "v0.11.0+build.2", formula: explicitFormula},
		{name: "newer than legacy formula", tag: "v0.11.0", formula: legacyFormula},
		{name: "newer than commented legacy formula", tag: "v0.11.0", formula: legacyMacURL + " # macOS archive\n" + legacyLinuxURL + " # Linux archive\n"},
		{name: "newer than legacy formula with single quotes", tag: "v0.11.0", formula: legacySingleQuotedURL + "\n"},
		{name: "newer than legacy formula with mixed quotes", tag: "v0.11.0", formula: legacyMacURL + "\n" + legacySingleQuotedURL + " # Linux archive\n"},
		{name: "newer than legacy formula with parenthesized URL", tag: "v0.11.0", formula: strings.Replace(legacySingleQuotedURL, "url ", "url(", 1) + ") # Linux archive\n"},
		{name: "older than legacy formula", tag: "v0.9.9", formula: legacyFormula, skipLog: "is already at 0.10.0"},
		{name: "older than commented explicit version", tag: "v0.11.0", formula: "  version \"0.12.0\" # pinned\n" + legacyFormula, skipLog: "is already at 0.12.0"},
		{name: "newer than commented explicit version", tag: "v0.13.0", formula: "  version \"0.12.0\" # pinned\n" + legacyFormula},
		{name: "older than parenthesized explicit version", tag: "v0.11.0", formula: "  version('0.12.0') # pinned\n" + legacyFormula, skipLog: "is already at 0.12.0"},
		{name: "supersedes prerelease formula", tag: "v0.10.0", formula: prereleaseFormula},
		{name: "older than prerelease formula", tag: "v0.9.9", formula: prereleaseFormula, skipLog: "is already at 0.10.0-rc.1"},
		{name: "supersedes alphanumeric prerelease", tag: "v0.10.0", formula: "  version \"0.10.0-01rc\"\n"},
		{name: "first formula", tag: "v0.10.0"},
		{name: "malformed explicit version", tag: "v0.11.0", formula: "  version \"unknown\"\n" + legacyFormula, errorLog: "Cannot determine the current version"},
		{name: "unrecognized explicit version", tag: "v0.11.0", formula: "  version ENV.fetch(\"WAVEFRONT_VERSION\")\n" + legacyFormula, errorLog: "Cannot determine the current version"},
		{name: "empty explicit version", tag: "v0.11.0", formula: "  version \"\"\n" + legacyFormula, errorLog: "Cannot determine the current version"},
		{name: "conflicting explicit versions", tag: "v0.13.0", formula: explicitFormula + "  version \"0.12.0\" # pinned\n" + legacyFormula, errorLog: "Cannot determine the current version"},
		{name: "malformed numeric prerelease", tag: "v0.10.0", formula: "  version \"0.10.0-rc.01\"\n", errorLog: "Cannot determine the current version"},
		{name: "conflicting legacy URLs", tag: "v0.11.0", formula: legacyFormula + strings.ReplaceAll(legacyFormula, "0.10.0", "0.9.0"), errorLog: "Cannot determine the current version"},
		{name: "conflicting legacy URLs with inline comment", tag: "v0.11.0", formula: legacyMacURL + "\n" + strings.ReplaceAll(legacyLinuxURL, "0.10.0", "0.12.0") + " # Linux archive\n", errorLog: "Cannot determine the current version"},
		{name: "conflicting legacy URLs with mixed quotes", tag: "v0.11.0", formula: legacyMacURL + "\n" + strings.ReplaceAll(legacySingleQuotedURL, "0.10.0", "0.12.0") + "\n", errorLog: "release URL versions 0.10.0 and 0.12.0 disagree"},
		{name: "malformed legacy URL alongside valid URL", tag: "v0.11.0", formula: legacyMacURL + "\n" + strings.TrimSuffix(legacyLinuxURL, `"`) + "'\n", errorLog: "unsupported legacy URL declaration"},
		{name: "unrecognized legacy URL alongside valid URL", tag: "v0.11.0", formula: legacyMacURL + "\n  url linux_archive", errorLog: "unsupported legacy URL declaration"},
		{name: "comparison error", tag: "v0.9.9", formula: explicitFormula, failSort: true, errorLog: "Cannot compare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "scripts", "release"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(renderer, filepath.Join(dir, "scripts", "release", "render-homebrew-formula.sh")); err != nil {
				t.Fatal(err)
			}
			if tc.formula != "" {
				writeReleaseFixture(t, filepath.Join(dir, "current.rb"), tc.formula, 0o644)
			}
			writeReleaseFixture(t, filepath.Join(dir, "git"), `#!/bin/bash
set -euo pipefail
case " $* " in
  *" clone "*)
    mkdir -p tap/Formula
    if [[ -f current.rb ]]; then cp current.rb tap/Formula/wavefront-bundle.rb; fi ;;
  " rev-parse HEAD ") printf '%040d\n' 1 ;;
  " symbolic-ref --short HEAD ") echo main ;;
  " diff --staged --quiet ") exit 1 ;;
  " config "*|" add "*|" commit "*) ;;
  *" push "*) cp Formula/wavefront-bundle.rb ../published.rb ;;
  *) printf 'Unexpected git command: %s\n' "$*" >&2; exit 1 ;;
esac
`, 0o755)
			writeReleaseFixture(t, filepath.Join(dir, "gh"), `#!/bin/bash
set -euo pipefail
[[ "$*" == 'api /users/test-app[bot] --jq .id' ]]
echo 123
`, 0o755)
			if tc.failSort {
				writeReleaseFixture(t, filepath.Join(dir, "sort"), "#!/bin/bash\necho 'simulated sort failure' >&2\nexit 2\n", 0o755)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("REF_NAME", tc.tag)
			t.Setenv("TAG", tc.tag)
			t.Setenv("APP_SLUG", "test-app")
			t.Setenv("BOT_USER_ID", "123")
			t.Setenv("REPO", "alternet-dev/wavefront")
			t.Setenv("WAVEFRONT_SHA_OVERRIDE_X86_64_UNKNOWN_LINUX_GNU", strings.Repeat("c", 64))
			t.Setenv("WAVEFRONT_SHA_OVERRIDE_AARCH64_UNKNOWN_LINUX_GNU", strings.Repeat("d", 64))

			var logs strings.Builder
			var ran []string
			var stepErr error
			stepOutputs := make(map[string]string)
			stepOutput := filepath.Join(dir, "step-output")
			for _, step := range tap.Steps {
				switch step.Name {
				case "Check whether the tag advances the tap", "Mint tap-write token", "Resolve App bot user id", "Render formula from release artifacts", "Publish formula to homebrew-tap":
				default:
					continue
				}
				if step.If != "" {
					if step.If != "steps.tap-version.outputs.update == 'true'" {
						t.Fatalf("unexpected condition on %q: %s", step.Name, step.If)
					}
					if stepOutputs["tap-version"] != "update=true\n" {
						continue
					}
				}
				ran = append(ran, step.Name)
				if step.Name == "Mint tap-write token" && step.Uses != "" {
					// Record the action without contacting GitHub or minting a token.
					continue
				}
				cmd := exec.Command("bash", "-c", step.Run)
				cmd.Dir = dir
				writeReleaseFixture(t, stepOutput, "", 0o644)
				cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+stepOutput)
				out, err := cmd.CombinedOutput()
				logs.Write(out)
				if step.ID != "" {
					output, readErr := os.ReadFile(stepOutput)
					if readErr != nil {
						t.Fatal(readErr)
					}
					stepOutputs[step.ID] = string(output)
				}
				if err != nil {
					stepErr = err
					break
				}
			}

			wantSteps := []string{"Check whether the tag advances the tap"}
			if tc.skipLog == "" && tc.errorLog == "" {
				wantSteps = append(wantSteps, "Mint tap-write token", "Resolve App bot user id", "Render formula from release artifacts", "Publish formula to homebrew-tap")
			}
			if !slices.Equal(ran, wantSteps) {
				t.Errorf("steps run: got %q, want %q", ran, wantSteps)
			}
			if tc.errorLog != "" {
				if stepErr == nil || !strings.Contains(logs.String(), tc.errorLog) {
					t.Errorf("expected the version check to fail and log %q, got %v\n%s", tc.errorLog, stepErr, logs.String())
				}
			} else if stepErr != nil {
				t.Fatalf("%s: %v\n%s", ran[len(ran)-1], stepErr, logs.String())
			}
			if tc.skipLog != "" && !strings.Contains(logs.String(), tc.skipLog) {
				t.Errorf("expected a skip log containing %q, got %q", tc.skipLog, logs.String())
			}

			published, err := os.ReadFile(filepath.Join(dir, "published.rb"))
			if tc.skipLog != "" || tc.errorLog != "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected no formula push for %s, got %v\n%s", tc.tag, err, published)
				}
				if decision := stepOutputs["tap-version"]; decision != "" {
					t.Errorf("expected no tap update output, got %q", decision)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := "  version \"" + strings.TrimPrefix(tc.tag, "v") + "\""; !strings.Contains(string(published), want) {
				t.Errorf("expected published formula to contain %q, got:\n%s", want, published)
			}
		})
	}
}

func TestNoPublicMacOSUploader(t *testing.T) {
	if _, err := os.Stat("upload-macos.sh"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the macOS upload script to be removed, got %v", err)
	}
}

func TestPackageLinuxRelease(t *testing.T) {
	for _, tool := range []string{"bash", "go", "shasum", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to package the Linux release", tool)
		}
	}
	var packageSteps []string
	for _, step := range readWorkflow(t, "release.yml").Jobs["build-binaries"].Steps {
		switch step.Name {
		case "Build release binary", "Package tarball":
			packageSteps = append(packageSteps, step.Run)
		}
	}
	if len(packageSteps) != 2 {
		t.Fatal("expected the release workflow to build and package a CLI")
	}
	for _, target := range []struct {
		name, goarch string
		machine      elf.Machine
	}{
		{"x86_64-unknown-linux-gnu", "amd64", elf.EM_X86_64},
		{"aarch64-unknown-linux-gnu", "arm64", elf.EM_AARCH64},
	} {
		t.Run(target.goarch, func(t *testing.T) {
			repo := t.TempDir()
			writeCLISource(t, repo)
			const tag = "v2.0@rc1"
			stage := "wavefront-bundle-" + tag + "-" + target.name
			archive := stage + ".tar.gz"
			t.Setenv("REF_NAME", tag)
			t.Setenv("TARGET", target.name)
			t.Setenv("GOOS", "linux")
			t.Setenv("GOARCH", target.goarch)
			t.Setenv("CGO_ENABLED", "0")
			for _, step := range packageSteps {
				runReleaseCommand(t, repo, "bash", "-c", step)
			}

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
			if binary.Machine != target.machine {
				t.Fatalf("expected %s ELF binary, got %s", target.machine, binary.Machine)
			}
		})
	}
}

func writeCLISource(t *testing.T, repo string) {
	t.Helper()
	for _, dir := range []string{"cmd/wavefront-bundle"} {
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
