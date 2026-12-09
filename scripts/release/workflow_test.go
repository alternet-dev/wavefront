package release_test

import (
	"debug/elf"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
		Steps    []struct{ Name, Run string }
	}
}

type runnerValuePosition int

const (
	runsOnValue runnerValuePosition = iota
	runnerLabelsValue
	runnerListEntry
)

type runnerLabelCandidate struct {
	text     string
	position runnerValuePosition
}

func workflowRunnerLabels(runsOn *yaml.Node) []runnerLabelCandidate {
	if runsOn.Kind == yaml.AliasNode {
		runsOn = runsOn.Alias
	}
	if runsOn.Kind == yaml.MappingNode {
		for index := 0; index < len(runsOn.Content); index += 2 {
			if runsOn.Content[index].Value == "labels" {
				return runnerLabelValues(runsOn.Content[index+1], runnerLabelsValue)
			}
		}
		return nil
	}
	return runnerLabelValues(runsOn, runsOnValue)
}

func runnerLabelValues(node *yaml.Node, position runnerValuePosition) []runnerLabelCandidate {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	candidates := []*yaml.Node{node}
	if node.Kind == yaml.SequenceNode {
		candidates = node.Content
		position = runnerListEntry
	}
	var labels []runnerLabelCandidate
	for _, candidate := range candidates {
		if candidate.Kind == yaml.AliasNode {
			candidate = candidate.Alias
		}
		if candidate.Kind == yaml.ScalarNode && candidate.ShortTag() == "!!str" {
			labels = append(labels, runnerLabelCandidate{text: candidate.Value, position: position})
		}
	}
	return labels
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
		for _, name := range nonLinuxRunnerJobs(t, readWorkflow(t, file.Name())) {
			t.Errorf("%s: job %s uses a macOS or Windows runner", file.Name(), name)
		}
	}
}

func TestWorkflowRunnerLabels(t *testing.T) {
	var workflow releaseWorkflow
	err := yaml.Unmarshal([]byte(`
jobs:
  linux-with-macos-target:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        target: [linux, macos]
  linux-with-runtime-targets:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        target: ${{ fromJSON(inputs.targets) }}
  linux-with-runtime-targets-and-runner-group:
    runs-on:
      group: build-runners
      labels: [self-hosted, linux]
    strategy:
      matrix:
        target: ${{ fromJSON(inputs.targets) }}
  linux-matrix-with-macos-target:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        include:
          - runner: ubuntu-latest
            target: macos
  linux-matrix-with-runtime-targets:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest]
        target: ${{ fromJSON(inputs.targets) }}
  linux-matrix-with-runtime-exclusions:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest]
        exclude: ${{ fromJSON(inputs.exclusions) }}
  linux-matrix-with-runtime-includes:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest]
        include: ${{ fromJSON('[{"target":"macos"}]') }}
  hosted-macos:
    runs-on: macos-latest
  hosted-macos-with-runtime-targets:
    runs-on: [macos-latest]
    strategy:
      matrix:
        target: ${{ fromJSON(inputs.targets) }}
  hosted-macos-from-matrix-with-runtime-targets:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest, macos-latest]
        target: ${{ fromJSON(inputs.targets) }}
  hosted-macos-from-matrix-with-runtime-exclusions:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest, macos-latest]
        exclude: ${{ fromJSON(inputs.exclusions) }}
  hosted-macos-from-matrix-with-runtime-includes:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest, macos-latest]
        include: ${{ fromJSON('[{"target":"macos"}]') }}
  hosted-macos-from-include:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        include:
          - runner: macos-15
            target: linux
  hosted-macos-from-labels:
    runs-on:
      group: build-runners
      labels: ${{ matrix.build.runner }}
    strategy:
      matrix:
        build:
          - runner: macos-latest
  windows-from-matrix-label-list:
    runs-on: [self-hosted, '${{ matrix.os }}']
    strategy:
      matrix:
        os: [linux, windows]
  excluded-macos:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, macos-latest]
        target: [a, b]
        exclude:
          - os: macos-latest
  restored-macos:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, macos-latest]
        target: [a, b]
        exclude:
          - os: macos-latest
        include:
          - os: macos-latest
            target: a
  overwritten-macos:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        target: [a, b]
        include:
          - runner: macos-latest
          - runner: ubuntu-latest
`), &workflow)
	if err != nil {
		t.Fatal(err)
	}
	got := nonLinuxRunnerJobs(t, workflow)
	slices.Sort(got)
	want := []string{
		"hosted-macos",
		"hosted-macos-from-include",
		"hosted-macos-from-labels",
		"hosted-macos-from-matrix-with-runtime-exclusions",
		"hosted-macos-from-matrix-with-runtime-includes",
		"hosted-macos-from-matrix-with-runtime-targets",
		"hosted-macos-with-runtime-targets",
		"restored-macos",
		"windows-from-matrix-label-list",
	}
	if !slices.Equal(got, want) {
		t.Errorf("jobs with macOS or Windows runners = %v, want %v", got, want)
	}
}

func TestWorkflowRunnerLabelsIgnoreNonLabels(t *testing.T) {
	for _, test := range []struct {
		runsOn       string
		wantNonLinux bool
	}{
		{runsOn: "42"},
		{runsOn: "[self-hosted, true]"},
		{runsOn: "{group: macos-latest, labels: {os: macos-latest}}"},
		{runsOn: "[true, macos-latest]", wantNonLinux: true},
		{runsOn: "{group: build-runners, labels: [42, windows-latest]}", wantNonLinux: true},
	} {
		t.Run(test.runsOn, func(t *testing.T) {
			var workflow releaseWorkflow
			data := "jobs:\n  build:\n    runs-on: " + test.runsOn + "\n"
			if err := yaml.Unmarshal([]byte(data), &workflow); err != nil {
				t.Fatal(err)
			}
			if got := nonLinuxRunnerJobs(t, workflow); slices.Contains(got, "build") != test.wantNonLinux {
				t.Errorf("jobs with macOS or Windows runners = %v, want build present: %t", got, test.wantNonLinux)
			}
		})
	}
}

func TestWorkflowRunnerLabelsWithScalarAxis(t *testing.T) {
	var workflow releaseWorkflow
	err := yaml.Unmarshal([]byte(`
jobs:
  linux:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest]
        target: macos
  macos:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [macos-latest]
        target: linux
`), &workflow)
	if err != nil {
		t.Fatal(err)
	}
	if got := nonLinuxRunnerJobs(t, workflow); !slices.Equal(got, []string{"macos"}) {
		t.Errorf("jobs with macOS or Windows runners = %v, want [macos]", got)
	}
}

func TestWorkflowRunnerLabelsWithMatrixObjects(t *testing.T) {
	for _, test := range []struct {
		runsOn       string
		wantNonLinux bool
	}{
		{runsOn: "${{ matrix.build }}", wantNonLinux: true},
		{runsOn: "[self-hosted, '${{ matrix.build }}']"},
		{runsOn: "{group: build-runners, labels: '${{ matrix.build }}'}"},
		{runsOn: "{group: build-runners, labels: ['${{ matrix.build }}']}"},
		{runsOn: "{group: build-runners, labels: '${{ matrix.build.labels }}'}", wantNonLinux: true},
	} {
		t.Run(test.runsOn, func(t *testing.T) {
			var workflow releaseWorkflow
			data := `
jobs:
  build:
    runs-on: ` + test.runsOn + `
    strategy:
      matrix:
        build:
          - labels: macos-latest
`
			if err := yaml.Unmarshal([]byte(data), &workflow); err != nil {
				t.Fatal(err)
			}
			if got := nonLinuxRunnerJobs(t, workflow); slices.Contains(got, "build") != test.wantNonLinux {
				t.Errorf("jobs with macOS or Windows runners = %v, want build present: %t", got, test.wantNonLinux)
			}
		})
	}
}

func TestWorkflowRunnerLabelsWithMatrixIndexes(t *testing.T) {
	const matrixAxes = `
        runner: [macos-latest]
        build:
          - runner: windows-latest
            runner.label: macos-15
        target: [ubuntu-latest]
`
	for _, test := range []struct {
		expression   string
		wantNonLinux bool
	}{
		{"matrix['runner']", true},
		{"matrix['build'].runner", true},
		{"matrix.build[ 'runner.label' ]", true},
		{"matrix['target']", false},
		{"matrix['runner'] && 'ubuntu-latest'", false},
	} {
		t.Run(test.expression, func(t *testing.T) {
			var workflow releaseWorkflow
			data := "jobs:\n  build:\n    runs-on: ${{ " + test.expression + " }}\n    strategy:\n      matrix:" + matrixAxes
			if err := yaml.Unmarshal([]byte(data), &workflow); err != nil {
				t.Fatal(err)
			}
			if got := nonLinuxRunnerJobs(t, workflow); slices.Contains(got, "build") != test.wantNonLinux {
				t.Errorf("jobs with macOS or Windows runners = %v, want build present: %t", got, test.wantNonLinux)
			}
		})
	}
}

func TestWorkflowRunnerLabelsIgnoreNonMatrixEntries(t *testing.T) {
	var workflow releaseWorkflow
	err := yaml.Unmarshal([]byte(`
jobs:
  linux:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest]
        exclude: 42
  macos:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [macos-latest]
        include: {runner: ubuntu-latest}
  excluded-macos:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest, macos-latest]
        exclude:
          - 42
          - runner: macos-latest
`), &workflow)
	if err != nil {
		t.Fatal(err)
	}
	if got := nonLinuxRunnerJobs(t, workflow); !slices.Equal(got, []string{"macos"}) {
		t.Errorf("jobs with macOS or Windows runners = %v, want [macos]", got)
	}
}

func TestWorkflowRunnerLabelsIgnoreNonMappingMatrix(t *testing.T) {
	var workflow releaseWorkflow
	err := yaml.Unmarshal([]byte(`
jobs:
  scalar-matrix:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix: 42
  hosted-macos:
    runs-on: ['${{ matrix.runner }}', macos-latest]
    strategy:
      matrix: &sequence [windows-latest]
  aliased-sequence-matrix:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix: *sequence
  hosted-windows:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix: {runner: [windows-latest]}
`), &workflow)
	if err != nil {
		t.Fatal(err)
	}
	got := nonLinuxRunnerJobs(t, workflow)
	slices.Sort(got)
	want := []string{"hosted-macos", "hosted-windows"}
	if !slices.Equal(got, want) {
		t.Errorf("jobs with macOS or Windows runners = %v, want %v", got, want)
	}
}

func nonLinuxRunnerJobs(t *testing.T, workflow releaseWorkflow) []string {
	t.Helper()
	var jobs []string
	for name, job := range workflow.Jobs {
		if hasNonLinuxRunner(t, workflowRunnerLabels(&job.RunsOn), job.Strategy.Matrix) {
			jobs = append(jobs, name)
		}
	}
	return jobs
}

var nonLinuxLabel = regexp.MustCompile(`(?i)^(macos|windows)(-|$)`)

var matrixRunnerProperty = regexp.MustCompile(`^(?:\.([\w-]+)|\[\s*'((?:[^']|'')*)'\s*\])`)

// Resolve direct matrix references with dot properties or quoted indexes.
func matrixRunnerPath(label string) []string {
	expr, ok := strings.CutPrefix(label, "${{")
	if !ok || !strings.HasSuffix(expr, "}}") {
		return nil
	}
	path, ok := strings.CutPrefix(strings.TrimSpace(strings.TrimSuffix(expr, "}}")), "matrix")
	if !ok {
		return nil
	}
	var keys []string
	path = strings.TrimSpace(path)
	for path != "" {
		property := matrixRunnerProperty.FindStringSubmatch(path)
		if property == nil {
			return nil
		}
		key := property[1]
		if key == "" {
			key = strings.ReplaceAll(property[2], "''", "'")
		}
		keys = append(keys, key)
		path = strings.TrimSpace(path[len(property[0]):])
	}
	return keys
}

func hasNonLinuxRunner(t *testing.T, labels []runnerLabelCandidate, matrix yaml.Node) bool {
	t.Helper()
	return slices.ContainsFunc(labels, func(label runnerLabelCandidate) bool {
		path := matrixRunnerPath(label.text)
		if path == nil {
			return nonLinuxLabel.MatchString(label.text)
		}
		for _, row := range matrixRows(t, matrix) {
			var value any = row
			for _, key := range path {
				fields, _ := value.(map[string]any)
				value = fields[key]
			}
			if hasNonLinuxMatrixLabel(value, label.position) {
				return true
			}
		}
		return false
	})
}

func hasNonLinuxMatrixLabel(value any, position runnerValuePosition) bool {
	if group, ok := value.(map[string]any); ok && position == runsOnValue {
		value = group["labels"]
	}
	if labels, ok := value.([]any); ok && position != runnerListEntry {
		return slices.ContainsFunc(labels, isNonLinuxLabel)
	}
	return isNonLinuxLabel(value)
}

func isNonLinuxLabel(value any) bool {
	label, ok := value.(string)
	return ok && nonLinuxLabel.MatchString(label)
}

func matrixRows(t *testing.T, node yaml.Node) []map[string]any {
	t.Helper()
	if node.Kind == yaml.AliasNode {
		node = *node.Alias
	}
	if node.Kind != yaml.MappingNode {
		// Only a static mapping can supply matrix rows.
		return nil
	}
	var matrix struct {
		Axes    map[string]yaml.Node `yaml:",inline"`
		Include yaml.Node
		Exclude yaml.Node
	}
	if err := node.Decode(&matrix); err != nil {
		t.Fatal(err)
	}
	includes := staticMatrixEntries(matrix.Include)
	excludes := staticMatrixEntries(matrix.Exclude)
	if len(matrix.Axes) == 0 && len(includes) > 0 {
		return includes
	}

	rows := []map[string]any{{}}
	for axis, node := range matrix.Axes {
		if node.Kind == yaml.AliasNode {
			node = *node.Alias
		}
		if node.Kind != yaml.SequenceNode {
			// Keep the axis declared for include matching. Only lists supply static values.
			continue
		}
		var values []any
		if err := node.Decode(&values); err != nil {
			t.Fatalf("matrix axis %q: %v", axis, err)
		}
		var expanded []map[string]any
		for _, row := range rows {
			for _, value := range values {
				next := maps.Clone(row)
				next[axis] = value
				expanded = append(expanded, next)
			}
		}
		rows = expanded
	}
	for _, entry := range excludes {
		rows = slices.DeleteFunc(rows, func(row map[string]any) bool { return matchesMatrix(row, entry) })
	}

	// Includes are matched against the original axes and applied in order.
	// Rows added by an include are standalone jobs.
	resolved := make([]map[string]any, len(rows))
	for i, row := range rows {
		resolved[i] = maps.Clone(row)
	}
	for _, entry := range includes {
		constraints := make(map[string]any)
		for key, value := range entry {
			if _, ok := matrix.Axes[key]; ok {
				constraints[key] = value
			}
		}
		matched := false
		for i, row := range rows {
			if matchesMatrix(row, constraints) {
				maps.Copy(resolved[i], entry)
				matched = true
			}
		}
		if !matched {
			resolved = append(resolved, entry)
		}
	}
	return resolved
}

func staticMatrixEntries(node yaml.Node) []map[string]any {
	if node.Kind == yaml.AliasNode {
		node = *node.Alias
	}
	if node.Kind != yaml.SequenceNode {
		// Only static lists can supply include or exclude entries.
		return nil
	}
	var entries []map[string]any
	for _, item := range node.Content {
		if item.Kind == yaml.AliasNode {
			item = item.Alias
		}
		if item.Kind != yaml.MappingNode {
			continue
		}
		var entry map[string]any
		if err := item.Decode(&entry); err == nil {
			entries = append(entries, entry)
		}
	}
	return entries
}

func matchesMatrix(row, filter map[string]any) bool {
	for key, value := range filter {
		if axis, ok := row[key]; !ok || !reflect.DeepEqual(axis, value) {
			return false
		}
	}
	return true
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
