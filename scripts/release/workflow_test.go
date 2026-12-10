package release_test

import (
	"debug/elf"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

const workflowsDir = "../../.github/workflows"

type releaseWorkflow struct {
	On   yaml.Node
	Jobs map[string]struct {
		Needs    yaml.Node
		If       string
		Strategy struct{ Matrix yaml.Node }
		Steps    []struct{ Name, Run string }
	}
}

func readWorkflow(t *testing.T, name string) releaseWorkflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workflowsDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return decodeReleaseWorkflow(t, data)
}

func decodeReleaseWorkflow(t *testing.T, data []byte) releaseWorkflow {
	t.Helper()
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
		name := file.Name()
		data, err := os.ReadFile(filepath.Join(workflowsDir, name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		result := checkWorkflowRunners(name, data)
		if result.workflowError != nil {
			t.Errorf("%s: %v", name, result.workflowError)
		}
		for _, issue := range result.typeErrors {
			t.Errorf("%s: job %s: %s: %s", issue.file, issue.job, issue.field, issue.detail)
		}
		for _, job := range result.nonLinuxJobs {
			t.Errorf("%s: job %s uses a macOS or Windows runner", name, job)
		}
	}
}

func TestWorkflowRunnerLabels(t *testing.T) {
	data := `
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
  hosted-macos-from-mixed-case-labels:
    runs-on: {group: build-runners, Labels: macos-latest}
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
  partially-overwritten-macos:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        channel: [stable, preview]
        include:
          - runner: macos-latest
          - channel: stable
            runner: ubuntu-latest
  windows-excluded-by-channel:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest, windows-latest]
        channel: [stable, preview]
        exclude:
          - runner: windows-latest
            channel: stable
          - runner: windows-latest
            channel: preview
`
	const file = "runners.yml"
	got := checkWorkflowRunners(file, []byte(data))
	want := []string{
		"hosted-macos",
		"hosted-macos-from-include",
		"hosted-macos-from-labels",
		"hosted-macos-from-matrix-with-runtime-exclusions",
		"hosted-macos-from-matrix-with-runtime-includes",
		"hosted-macos-from-matrix-with-runtime-targets",
		"hosted-macos-from-mixed-case-labels",
		"hosted-macos-with-runtime-targets",
		"partially-overwritten-macos",
		"restored-macos",
		"windows-from-matrix-label-list",
	}
	assertRunnerCheck(t, got, file, want, "")
}

func TestWorkflowRunnerLabelsReportNonLabels(t *testing.T) {
	for _, test := range []struct {
		runsOn   string
		field    string
		nonLinux bool
	}{
		{"42", "runs-on", false},
		{"null", "runs-on", false},
		{"[self-hosted, true]", "runs-on[1]", false},
		{"{group: macos-latest, labels: {os: macos-latest}}", "runs-on.labels", false},
		{"{labels: ubuntu-latest, group: [macos-latest]}", "runs-on.group", false},
		{"{Labels: ubuntu-latest, Group: false}", "runs-on.group", false},
		{"{}", "runs-on", false},
		{"{runner: macos-latest}", "runs-on", false},
		{"[true, macos-latest]", "runs-on[0]", true},
		{"{group: build-runners, labels: [42, windows-latest]}", "runs-on.labels[0]", true},
	} {
		t.Run(test.runsOn, func(t *testing.T) {
			const file = "build.yml"
			data := "jobs:\n  build:\n    runs-on: " + test.runsOn + "\n  later:\n    runs-on: windows-latest\n"
			got := checkWorkflowRunners(file, []byte(data))
			wantJobs := []string{"later"}
			if test.nonLinux {
				wantJobs = []string{"build", "later"}
			}
			assertRunnerCheck(t, got, file, wantJobs, test.field)
		})
	}
}

func TestWorkflowRunnerLabelsReportMatrixTypes(t *testing.T) {
	for _, test := range []struct {
		name, matrix, field string
	}{
		{"scalar-matrix", "42", "strategy.matrix"},
		{"null-matrix", "null", "strategy.matrix"},
		{"aliased-sequence-matrix", "*runner-labels", "strategy.matrix"},
		{"scalar-axis", "{runner: [ubuntu-latest], target: macos}", "strategy.matrix.target"},
		{"scalar-include", "{runner: [ubuntu-latest], include: 42}", "strategy.matrix.include"},
		{"mapping-exclude", "{runner: [ubuntu-latest], exclude: {runner: ubuntu-latest}}", "strategy.matrix.exclude"},
		{"scalar-include-entry", "{runner: [ubuntu-latest], include: [true, {runner: ubuntu-latest}]}", "strategy.matrix.include[0]"},
		{"scalar-exclude-entry", "{runner: [ubuntu-latest, macos-latest], exclude: [42, {runner: macos-latest}]}", "strategy.matrix.exclude[0]"},
		{"scalar-resolved-runner", "{runner: [42]}", "runs-on"},
		{"null-resolved-runner", "{runner: [null]}", "runs-on"},
		{"invalid-resolved-label", "{runner: [[ubuntu-latest, true]]}", "runs-on[1]"},
		{"invalid-resolved-group", "{runner: [{group: false, labels: ubuntu-latest}]}", "runs-on.group"},
		{"missing-resolved-selector", "{runner: [{runner: macos-latest}]}", "runs-on"},
		{"invalid-included-runner", "{include: [{runner: false}]}", "runs-on"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const file = "matrix.yml"
			data := `
runner-labels: &runner-labels [windows-latest]
jobs:
  build:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix: ` + test.matrix + `
  later:
    runs-on: windows-latest
`
			got := checkWorkflowRunners(file, []byte(data))
			assertRunnerCheck(t, got, file, []string{"later"}, test.field)
		})
	}
}

func TestWorkflowRunnerLabelsAcceptExpressions(t *testing.T) {
	const file = "expressions.yml"
	data := `
jobs:
  runtime-runner:
    runs-on: ${{ inputs.runner }}
  runtime-labels:
    runs-on:
      group: ${{ inputs.group }}
      labels: ${{ inputs.labels }}
  runtime-matrix:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix: ${{ fromJSON(inputs.matrix) }}
  runtime-entries:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [macos-latest, '${{ inputs.runner }}']
        target: ${{ fromJSON(inputs.targets) }}
        include: ['${{ fromJSON(inputs.entry) }}']
        exclude: ['${{ fromJSON(inputs.entry) }}']
  runtime-object:
    runs-on: ${{ matrix.build.runner }}
    strategy:
      matrix:
        build: ['${{ inputs.build }}', {runner: macos-latest}]
  matrix-group:
    runs-on:
      group: ${{ matrix.group }}
      labels: ['${{ inputs.label }}', ubuntu-latest]
    strategy:
      matrix:
        group: [macos-latest]
  numeric-target:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest]
        target: [42, false]
  unused-matrix:
    runs-on: ubuntu-latest
    strategy:
      matrix: 42
  reusable-workflow:
    uses: ./.github/workflows/reusable.yml
`
	got := checkWorkflowRunners(file, []byte(data))
	assertRunnerCheck(t, got, file, []string{"runtime-entries", "runtime-object"}, "")
}

func assertRunnerCheck(t *testing.T, got runnerCheckResult, file string, wantJobs []string, wantField string) {
	t.Helper()
	if got.workflowError != nil {
		t.Errorf("%s: %v", file, got.workflowError)
	}
	if !slices.Equal(got.nonLinuxJobs, wantJobs) {
		t.Errorf("jobs with macOS or Windows runners = %v, want %v", got.nonLinuxJobs, wantJobs)
	}
	if wantField == "" {
		if len(got.typeErrors) != 0 {
			t.Errorf("runner type errors = %+v, want none", got.typeErrors)
		}
		return
	}
	if len(got.typeErrors) != 1 {
		t.Errorf("runner type errors = %+v, want one for %s: job build: %s", got.typeErrors, file, wantField)
		return
	}
	issue := got.typeErrors[0]
	if issue.file != file || issue.job != "build" || issue.field != wantField {
		t.Errorf("runner type error = %+v, want %s: job build: %s", issue, file, wantField)
	}
}

func TestWorkflowRunnerLabelsWithMatrixObjects(t *testing.T) {
	for _, test := range []struct {
		runsOn       string
		wantNonLinux bool
		wantField    string
	}{
		{runsOn: "${{ matrix.build }}", wantNonLinux: true},
		{runsOn: "[self-hosted, '${{ matrix.build }}']", wantField: "runs-on[1]"},
		{runsOn: "{group: build-runners, labels: '${{ matrix.build }}'}", wantField: "runs-on.labels"},
		{runsOn: "{group: build-runners, labels: ['${{ matrix.build }}']}", wantField: "runs-on.labels[0]"},
		{runsOn: "{group: build-runners, labels: '${{ matrix.build.labels }}'}", wantNonLinux: true},
	} {
		t.Run(test.runsOn, func(t *testing.T) {
			const file = "objects.yml"
			data := `
jobs:
  build:
    runs-on: ` + test.runsOn + `
    strategy:
      matrix:
        build:
          - labels: macos-latest
`
			got := checkWorkflowRunners(file, []byte(data))
			var wantJobs []string
			if test.wantNonLinux {
				wantJobs = []string{"build"}
			}
			assertRunnerCheck(t, got, file, wantJobs, test.wantField)
		})
	}
}

func TestWorkflowRunnerLabelsWithMatrixIndexes(t *testing.T) {
	const matrixAxes = `
        runner: [macos-latest]
        build:
          - runner: windows-latest
            runner.label: macos-15
            labels: [macos-latest, ubuntu-latest]
        target: [ubuntu-latest]
`
	for _, test := range []struct {
		expression   string
		wantNonLinux bool
	}{
		{"matrix['runner']", true},
		{"matrix.RUNNER", true},
		{"matrix. runner", true},
		{"matrix . build . runner", true},
		{"MATRIX['BUild'].RUNNER", true},
		{"matrix['build'].runner", true},
		{"matrix.build[ 'runner.label' ]", true},
		{"matrix.build.labels[ 0 ]", true},
		{"matrix.build.labels[1]", false},
		{"matrix.build.labels[2]", false},
		{"matrix['target']", false},
		{"matrix['runner'] && 'ubuntu-latest'", false},
	} {
		t.Run(test.expression, func(t *testing.T) {
			const file = "indexes.yml"
			data := "jobs:\n  build:\n    runs-on: ${{ " + test.expression + " }}\n    strategy:\n      matrix:" + matrixAxes
			got := checkWorkflowRunners(file, []byte(data))
			var wantJobs []string
			if test.wantNonLinux {
				wantJobs = []string{"build"}
			}
			assertRunnerCheck(t, got, file, wantJobs, "")
		})
	}
}

func TestWorkflowRunnerLabelsWithMixedCaseWorkflowFields(t *testing.T) {
	const file = "case.yml"
	data := []byte(`
Jobs:
  build:
    Runs-On: ${{ matrix.runner }}
    Strategy:
      Matrix:
        runner: [{Group: build-runners, Labels: windows-latest}]
`)
	assertRunnerCheck(t, checkWorkflowRunners(file, data), file, []string{"build"}, "")
}

func TestWorkflowRunnerLabelsWithNumericMatrixRules(t *testing.T) {
	const file = "numeric-rules.yml"
	data := []byte(`
jobs:
  excluded:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [macos-latest]
        version: [1]
        exclude: [{version: 1.0}]
  overwritten:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        config: [{versions: [1.0]}]
        include:
          - {config: {versions: [1]}, runner: macos-latest}
          - {runner: ubuntu-latest}
  reachable:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [macos-latest]
        version: [1]
        exclude: [{version: "1"}, {version: true}, {version: 1.5}]
`)
	assertRunnerCheck(t, checkWorkflowRunners(file, data), file, []string{"reachable"}, "")
}

func TestWorkflowRunnerLabelsReportMalformedJobs(t *testing.T) {
	const file = "jobs.yml"
	for _, value := range []string{"42", "null"} {
		t.Run(value, func(t *testing.T) {
			data := []byte("jobs:\n  build: " + value + "\n  later:\n    runs-on: windows-latest\n")
			assertRunnerCheck(t, checkWorkflowRunners(file, data), file, []string{"later"}, "job")
		})
	}
}

func TestWorkflowRunnerLabelsReportInvalidMatrixAccess(t *testing.T) {
	for _, test := range []struct{ path, build string }{
		{".runner", "42"},
		{".runner", "[ubuntu-latest]"},
		{"['runner']", "[ubuntu-latest]"},
		{".labels[0]", "{labels: 42}"},
		{".labels[0]", "{labels: [true]}"},
	} {
		t.Run(test.path+" in "+test.build, func(t *testing.T) {
			const file = "paths.yml"
			data := `
jobs:
  build:
    runs-on: ${{ matrix.build` + test.path + ` }}
    strategy:
      matrix:
        build: [` + test.build + `]
  later:
    runs-on: windows-latest
`
			assertRunnerCheck(t, checkWorkflowRunners(file, []byte(data)), file, []string{"later"}, "runs-on")
		})
	}
}

func TestWorkflowRunnerLabelsWithUnrelatedMatrixAxes(t *testing.T) {
	const file = "large-matrix.yml"
	var fixture strings.Builder
	fixture.WriteString(`
jobs:
  build:
    runs-on: ${{ matrix.runner }}
    strategy:
      matrix:
        runner: [ubuntu-latest, windows-latest, macos-latest]
        channel: [stable, preview]
        exclude:
          - runner: macos-latest
          - runner: windows-latest
            channel: stable
`)
	for i := range 12 {
		fmt.Fprintf(&fixture, "        target%d: [a, b]\n", i)
	}
	assertRunnerCheck(t, checkWorkflowRunners(file, []byte(fixture.String())), file, []string{"build"}, "")
}

func TestWorkflowRunnerLabelsWithSharedExclusionAxis(t *testing.T) {
	const file = "shared-exclusion-axis.yml"
	var fixture strings.Builder
	fixture.WriteString(`
jobs:
  build:
    runs-on: ${{ matrix.z-runner }}
    strategy:
      matrix:
        z-runner: [ubuntu-latest, macos-latest]
`)
	const axes = 28
	for i := range axes {
		fmt.Fprintf(&fixture, "        axis%d: [a, b]\n", i)
	}
	fixture.WriteString("        exclude:\n")
	for i := range axes {
		fmt.Fprintf(&fixture, "          - {axis%d: a, z-runner: macos-latest}\n", i)
		fmt.Fprintf(&fixture, "          - {axis%d: b, z-runner: ubuntu-latest}\n", i)
	}
	assertRunnerCheck(t, checkWorkflowRunners(file, []byte(fixture.String())), file, []string{"build"}, "")
}

func TestWorkflowRunnerLabelsWithLargeMatrix(t *testing.T) {
	const file = "large-matrix-rules.yml"
	for _, test := range []struct {
		name, runsOn, runners, matrixTail string
		wantJobs                          []string
		wantField                         string
	}{
		{
			name: "literal runner", runsOn: "ubuntu-latest", runners: "[macos-latest, false]",
			wantJobs: []string{"later"},
		},
		{
			name: "Linux axis", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest]",
			wantJobs: []string{"later"},
		},
		{
			name: "excluded macOS label", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest, macos-latest]",
			matrixTail: "          - {runner: macos-latest}\n",
			wantJobs:   []string{"later"},
		},
		{
			name: "excluded wrong type", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest, false]",
			matrixTail: "          - {runner: false}\n",
			wantJobs:   []string{"later"},
		},
		{
			name: "excluded across both values of an axis", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest, macos-latest]",
			matrixTail: "          - {runner: macos-latest, b-pair27: a}\n          - {runner: macos-latest, b-pair27: b}\n",
			wantJobs:   []string{"later"},
		},
		{
			name: "conditionally excluded macOS label", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest, macos-latest]",
			matrixTail: "          - {runner: macos-latest, b-pair27: a}\n",
			wantJobs:   []string{"build", "later"},
		},
		{
			name: "reachable wrong type", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest, false]",
			wantJobs: []string{"later"}, wantField: "runs-on",
		},
		{
			name: "included Windows label", runsOn: "${{ matrix.runner }}", runners: "[ubuntu-latest]",
			matrixTail: "        include: [{runner: windows-latest}]\n",
			wantJobs:   []string{"build", "later"},
		},
		{
			name: "overwritten included label", runsOn: "${{ matrix.label }}", runners: "[ubuntu-latest]",
			matrixTail: "        include: [{label: macos-latest}, {label: ubuntu-latest}]\n",
			wantJobs:   []string{"later"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var fixture strings.Builder
			fmt.Fprintf(&fixture, `
jobs:
  build:
    runs-on: %s
    strategy:
      matrix:
        runner: %s
`, test.runsOn, test.runners)
			const pairs = 28
			for i := range pairs {
				fmt.Fprintf(&fixture, "        a-pair%02d: [a, b]\n        b-pair%02d: [a, b]\n", i, i)
			}
			fixture.WriteString("        exclude:\n")
			for i := range pairs {
				fmt.Fprintf(&fixture, "          - {a-pair%02d: a, b-pair%02d: b}\n", i, i)
				fmt.Fprintf(&fixture, "          - {a-pair%02d: b, b-pair%02d: a}\n", i, i)
			}
			fixture.WriteString(test.matrixTail)
			fixture.WriteString("  later:\n    runs-on: windows-latest\n")
			got := checkWorkflowRunners(file, []byte(fixture.String()))
			assertRunnerCheck(t, got, file, test.wantJobs, test.wantField)
			if test.wantField != "" && len(got.typeErrors) == 1 && !strings.Contains(got.typeErrors[0].detail, "got bool") {
				t.Errorf("expected a Boolean runner type diagnostic, got %q", got.typeErrors[0].detail)
			}
		})
	}
}

func TestWorkflowRunnerLabelsAtSearchLimit(t *testing.T) {
	const file = "search-limit.yml"
	for _, test := range []struct {
		name, runsOn, runners, includes string
		wantJobs                        []string
		wantField                       string
	}{
		{"literal runner", "ubuntu-latest", "ubuntu-latest, macos-latest, false", "", []string{"later"}, ""},
		{"static Linux label", "${{ matrix.runner }}", "ubuntu-latest", "", []string{"later"}, ""},
		{"excluded macOS label and wrong type", "${{ matrix.runner }}", "ubuntu-latest, macos-latest, false", "", []string{"later"}, ""},
		{"include for an unrelated property", "${{ matrix.runner }}", "ubuntu-latest", "        include: [{label: windows-latest}, {label: ubuntu-latest}]\n", []string{"later"}, ""},
		{"overwritten included values", "${{ matrix.label }}", "ubuntu-latest", "        include: [{label: windows-latest}, {label: false}, {label: ubuntu-latest}]\n", []string{"later"}, ""},
		{"late matching include is overwritten", "${{ matrix.label }}", "ubuntu-latest", "        include: [{target: c, label: windows-latest}, {label: ubuntu-latest}]\n", []string{"later"}, ""},
		{"late matching values reach runs-on", "${{ matrix.label }}", "ubuntu-latest", "        include: [{target: c, label: windows-latest}, {target: d, label: false}, {target: a, label: ubuntu-latest}]\n", []string{"build", "later"}, "runs-on"},
		{"unmatched include creates a standalone job", "${{ matrix.label }}", "ubuntu-latest", "        include: [{target: b, label: windows-latest}, {label: ubuntu-latest}]\n", []string{"build", "later"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Put the exceptional targets after thousands of equivalent choices.
			data := fmt.Sprintf(`
jobs:
  build:
    runs-on: %s
    strategy:
      matrix:
        runner: [%s]
        target: [%sc, d]
        exclude:
          - {target: b}
          - {runner: macos-latest}
          - {runner: false}
%s  later:
    runs-on: windows-latest
`, test.runsOn, test.runners, strings.Repeat("a, ", 5000), test.includes)
			assertRunnerCheck(t, checkWorkflowRunners(file, []byte(data)), file, test.wantJobs, test.wantField)
		})
	}
}

type runnerTypeError struct{ file, job, field, detail string }

type runnerCheckResult struct {
	nonLinuxJobs  []string
	typeErrors    []runnerTypeError
	workflowError error
}

type jobRunnerCheck struct {
	report   func(field, detail string)
	matrix   func() runnerMatrix
	nonLinux bool
}

func checkWorkflowRunners(file string, data []byte) runnerCheckResult {
	// Decode jobs separately so a bad shape cannot stop the scan.
	var workflow map[string]yaml.Node
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		return runnerCheckResult{workflowError: err}
	}
	var jobs map[string]yaml.Node
	if node, ok := workflowProperty(workflow, "jobs"); ok {
		if err := node.Decode(&jobs); err != nil {
			return runnerCheckResult{workflowError: err}
		}
	}
	var result runnerCheckResult
	for _, name := range slices.Sorted(maps.Keys(jobs)) {
		node := jobs[name]
		check := jobRunnerCheck{
			report: func(field, detail string) {
				issue := runnerTypeError{file, name, field, detail}
				if !slices.Contains(result.typeErrors, issue) {
					result.typeErrors = append(result.typeErrors, issue)
				}
			},
		}
		var job map[string]yaml.Node
		if err := node.Decode(&job); err != nil {
			check.report("job", err.Error())
			continue
		}
		if job == nil {
			check.report("job", "expected a mapping, got null")
			continue
		}
		runsOn, ok := workflowProperty(job, "runs-on")
		if !ok {
			continue
		}
		var value any
		if err := runsOn.Decode(&value); err != nil {
			check.report("runs-on", err.Error())
			continue
		}
		strategy, _ := workflowProperty(job, "strategy")
		check.matrix = sync.OnceValue(func() runnerMatrix {
			return check.readMatrix(strategy)
		})
		check.runnerValue(value, runsOnValue, "runs-on", true)
		if check.nonLinux {
			result.nonLinuxJobs = append(result.nonLinuxJobs, name)
		}
	}
	return result
}

type runnerValuePosition string

const (
	runsOnValue       runnerValuePosition = "a string, list of strings, or runner mapping"
	runnerLabelsValue runnerValuePosition = "a string or list of strings"
	runnerGroupValue  runnerValuePosition = "a string"
	runnerListEntry   runnerValuePosition = "a runner label string"
)

func (check *jobRunnerCheck) wrongType(field, expected string, value any) {
	check.report(field, fmt.Sprintf("expected %s, got %T", expected, value))
}

var nonLinuxLabel = regexp.MustCompile(`(?i)^(macos|windows)(-|$)`)

var matrixRunnerProperty = regexp.MustCompile(`^(?:\.\s*([\w-]+)|\[\s*(?:'((?:[^']|'')*)'|(-?[0-9]+))\s*\])`)

type matrixAccess struct {
	key       string
	subscript bool
}

// Resolve direct matrix references with dot properties and bracket indexes.
func matrixRunnerPath(label string) []matrixAccess {
	expr, ok := strings.CutPrefix(strings.TrimSpace(label), "${{")
	if !ok || !strings.HasSuffix(expr, "}}") {
		return nil
	}
	expr = strings.TrimSpace(strings.TrimSuffix(expr, "}}"))
	if len(expr) < len("matrix") || !strings.EqualFold(expr[:len("matrix")], "matrix") {
		return nil
	}
	var accesses []matrixAccess
	path := strings.TrimSpace(expr[len("matrix"):])
	for path != "" {
		property := matrixRunnerProperty.FindStringSubmatch(path)
		if property == nil {
			return nil
		}
		access := matrixAccess{key: property[1], subscript: property[1] == ""}
		if access.subscript {
			access.key = strings.ReplaceAll(property[2], "''", "'") + property[3]
		}
		accesses = append(accesses, access)
		path = strings.TrimSpace(path[len(property[0]):])
	}
	return accesses
}

func (check *jobRunnerCheck) runnerValue(value any, position runnerValuePosition, field string, resolveMatrix bool) {
	switch value := value.(type) {
	case string:
		if resolveMatrix {
			if path := matrixRunnerPath(value); len(path) > 0 {
				check.matrix().eachValue(path[0].key, func(root any) {
					if resolved, ok := check.matrixRunnerValue(root, path[1:], field); ok {
						check.runnerValue(resolved, position, field, false)
					}
				})
				return
			}
		}
		if position != runnerGroupValue && nonLinuxLabel.MatchString(value) {
			check.nonLinux = true
		}
		return
	case []any:
		if position == runsOnValue || position == runnerLabelsValue {
			for i, entry := range value {
				check.runnerValue(entry, runnerListEntry, fmt.Sprintf("%s[%d]", field, i), resolveMatrix)
			}
			return
		}
	case map[string]any:
		if position == runsOnValue {
			group, hasGroup := workflowProperty(value, "group")
			labels, hasLabels := workflowProperty(value, "labels")
			if hasGroup {
				check.runnerValue(group, runnerGroupValue, field+".group", resolveMatrix)
			}
			if hasLabels {
				check.runnerValue(labels, runnerLabelsValue, field+".labels", resolveMatrix)
			}
			if !hasGroup && !hasLabels {
				check.report(field, "expected a runner mapping with group or labels")
			}
			return
		}
	}
	check.wrongType(field, string(position), value)
}

func (check *jobRunnerCheck) matrixRunnerValue(value any, path []matrixAccess, field string) (any, bool) {
	for _, access := range path {
		if isExpression(value) {
			return nil, false
		}
		switch collection := value.(type) {
		case map[string]any:
			var ok bool
			value, ok = workflowProperty(collection, access.key)
			if !ok {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(access.key)
			if !access.subscript || errors.Is(err, strconv.ErrSyntax) {
				check.wrongType(field, "a mapping to resolve property "+access.key, value)
				return nil, false
			}
			if err != nil || index < 0 || index >= len(collection) {
				return nil, false
			}
			value = collection[index]
		default:
			check.wrongType(field, "a matrix mapping or list to resolve "+access.key, value)
			return nil, false
		}
	}
	return value, true
}

func workflowProperty[V any](fields map[string]V, key string) (V, bool) {
	if value, ok := fields[key]; ok {
		return value, true
	}
	for name, value := range fields {
		if strings.EqualFold(name, key) {
			return value, true
		}
	}
	var zero V
	return zero, false
}

type matrixInclude struct {
	values      map[string]any
	constraints map[string]any
}

type runnerMatrix struct {
	axes     map[string][]any
	includes []matrixInclude
	excludes []map[string]any
}

func (check *jobRunnerCheck) readMatrix(strategyNode yaml.Node) runnerMatrix {
	var result runnerMatrix
	if strategyNode.Kind == 0 {
		return result
	}
	var strategyValue any
	if err := strategyNode.Decode(&strategyValue); err != nil {
		check.report("strategy", err.Error())
		return result
	}
	strategy, ok := strategyValue.(map[string]any)
	if !ok {
		if !isExpression(strategyValue) {
			check.wrongType("strategy", "a mapping", strategyValue)
		}
		return result
	}
	value, ok := workflowProperty(strategy, "matrix")
	if !ok || isExpression(value) {
		// A runtime matrix has no values to resolve from the workflow YAML.
		return result
	}
	matrix, ok := value.(map[string]any)
	if !ok {
		check.wrongType("strategy.matrix", "a mapping", value)
		return result
	}
	result.axes = make(map[string][]any)
	for _, axis := range slices.Sorted(maps.Keys(matrix)) {
		key := strings.ToLower(axis)
		if key == "include" || key == "exclude" {
			continue
		}
		value := matrix[axis]
		values, ok := value.([]any)
		if !ok && !isExpression(value) {
			check.wrongType("strategy.matrix."+axis, "a list", value)
		}
		// A runtime axis is declared but supplies no static values.
		result.axes[key] = values
	}
	result.excludes = check.matrixEntries(matrix, "exclude")
	for _, entry := range check.matrixEntries(matrix, "include") {
		constraints := make(map[string]any)
		for key, value := range entry {
			if _, ok := result.axes[key]; ok {
				constraints[key] = value
			}
		}
		result.includes = append(result.includes, matrixInclude{entry, constraints})
	}
	return result
}

func (matrix runnerMatrix) eachValue(property string, yield func(any)) {
	key := strings.ToLower(property)
	var includes []matrixInclude
	var overrides []map[string]any
	for _, include := range matrix.includes {
		if _, ok := include.values[key]; ok {
			includes = append(includes, include)
			overrides = append(overrides, include.constraints)
		}
	}
	if len(matrix.axes[key]) == 0 && len(includes) == 0 {
		return
	}
	hasOriginalRows := len(matrix.axes) > 0
	for _, values := range matrix.axes {
		if values != nil && len(values) == 0 {
			hasOriginalRows = false
			break
		}
	}
	if hasOriginalRows {
		for _, value := range matrix.axes[key] {
			if matrix.hasRow(map[string]any{key: value}, matrix.excludes, overrides) {
				yield(value)
			}
		}
	}
	for i, include := range includes {
		// An include can supply the value on a surviving original row until
		// a later matching include overrides it. Without an original match,
		// the include supplies its value on a standalone row.
		fixed := include.constraints
		if !hasOriginalRows || !matrix.canAssign(fixed) ||
			matrix.hasRow(fixed, matrix.excludes, overrides[i+1:]) || !matrix.hasRow(fixed, matrix.excludes) {
			yield(include.values[key])
		}
	}
}

func (matrix runnerMatrix) canAssign(fixed map[string]any) bool {
	for axis, value := range fixed {
		if !slices.ContainsFunc(matrix.axes[axis], func(choice any) bool {
			return matrixValuesEqual(choice, value)
		}) {
			return false
		}
	}
	return true
}

// hasRow finds one original row with the fixed assignments that avoids all
// forbidden rules. The rule sets contain exclusions and applicable overrides.
func (matrix runnerMatrix) hasRow(fixed map[string]any, forbidden ...[]map[string]any) bool {
	var rules []map[string]any
	ruleCount := make(map[string]int)
	firstRule := make(map[string]int)
	for _, set := range forbidden {
	nextRule:
		for _, rule := range set {
			switch matrixRuleState(fixed, rule) {
			case matrixRuleMatched:
				return false
			case matrixRuleMismatch:
				continue
			}
			for axis := range rule {
				// Absent and runtime axes supply no static values to match.
				if matrix.axes[axis] == nil {
					continue nextRule
				}
			}
			for axis := range rule {
				if _, assigned := fixed[axis]; assigned {
					continue
				}
				if ruleCount[axis] == 0 {
					firstRule[axis] = len(rules)
				}
				ruleCount[axis]++
			}
			rules = append(rules, rule)
		}
	}
	if len(rules) == 0 {
		return true
	}
	axes := slices.Collect(maps.Keys(ruleCount))
	// Try axes shared by many rules first. Keep axes from the same rule
	// together on ties so the rule can be resolved early.
	slices.SortFunc(axes, func(a, b string) int {
		if diff := ruleCount[b] - ruleCount[a]; diff != 0 {
			return diff
		}
		if diff := firstRule[a] - firstRule[b]; diff != 0 {
			return diff
		}
		return strings.Compare(a, b)
	})
	type searchState struct {
		depth int
		rules string
	}
	seen := make(map[searchState]bool)
	row := maps.Clone(fixed)
	var visit func(int) bool
	visit = func(depth int) bool {
		states := make([]byte, len(rules))
		pending := false
		for i, rule := range rules {
			states[i] = matrixRuleState(row, rule)
			if states[i] == matrixRuleMatched {
				return false
			}
			pending = pending || states[i] == matrixRulePending
		}
		if !pending {
			return true
		}
		// Equivalent partial rows leave the same choices for the remaining axes.
		state := searchState{depth, string(states)}
		if seen[state] {
			return false
		}
		seen[state] = true
		axis := axes[depth]
		for _, value := range matrix.axes[axis] {
			row[axis] = value
			if visit(depth + 1) {
				return true
			}
		}
		delete(row, axis)
		return false
	}
	return visit(0)
}

func (check *jobRunnerCheck) matrixEntries(matrix map[string]any, key string) []map[string]any {
	value, ok := workflowProperty(matrix, key)
	if !ok || isExpression(value) {
		return nil
	}
	field := "strategy.matrix." + key
	list, ok := value.([]any)
	if !ok {
		check.wrongType(field, "a list of mappings", value)
		return nil
	}
	var entries []map[string]any
	for i, item := range list {
		if entry, ok := item.(map[string]any); ok {
			fields := make(map[string]any, len(entry))
			for name, value := range entry {
				fields[strings.ToLower(name)] = value
			}
			entries = append(entries, fields)
		} else if !isExpression(item) {
			check.wrongType(fmt.Sprintf("%s[%d]", field, i), "a mapping", item)
		}
	}
	return entries
}

func isExpression(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "${{")
	return ok && strings.HasSuffix(body, "}}")
}

const (
	matrixRuleMismatch byte = iota
	matrixRulePending
	matrixRuleMatched
)

func matrixRuleState(row, filter map[string]any) byte {
	state := matrixRuleMatched
	for key, value := range filter {
		if axis, ok := row[key]; !ok {
			state = matrixRulePending
		} else if !matrixValuesEqual(axis, value) {
			return matrixRuleMismatch
		}
	}
	return state
}

func matrixValuesEqual(a, b any) bool {
	switch a := a.(type) {
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, matrixValuesEqual)
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, matrixValuesEqual)
	default:
		return reflect.DeepEqual(matrixNumericValue(a), matrixNumericValue(b))
	}
}

// GitHub Actions stores YAML integers and decimals as the same number type.
func matrixNumericValue(value any) any {
	switch value := value.(type) {
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case uint64:
		return float64(value)
	default:
		return value
	}
}

func TestReleasePublishesOnLinux(t *testing.T) {
	checkReleasePublishesOnLinux(t, readWorkflow(t, "release.yml"))

	t.Run("wrong-typed runs-on", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(workflowsDir, "release.yml"))
		if err != nil {
			t.Fatal(err)
		}
		var fixture struct {
			Jobs   map[string]map[string]yaml.Node
			Fields map[string]yaml.Node `yaml:",inline"`
		}
		if err := yaml.Unmarshal(data, &fixture); err != nil {
			t.Fatal(err)
		}
		fixture.Jobs["build-binaries"]["runs-on"] = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "42"}
		modified, err := yaml.Marshal(fixture)
		if err != nil {
			t.Fatal(err)
		}
		checkReleasePublishesOnLinux(t, decodeReleaseWorkflow(t, modified))
	})
}

func checkReleasePublishesOnLinux(t *testing.T, workflow releaseWorkflow) {
	t.Helper()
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
