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
		"hosted-macos-with-runtime-targets",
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
	assertRunnerCheck(t, got, file, []string{"runtime-entries"}, "")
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

func TestWorkflowRunnerLabelsReportMalformedJobs(t *testing.T) {
	const file = "jobs.yml"
	data := []byte("jobs:\n  build: 42\n  later:\n    runs-on: windows-latest\n")
	assertRunnerCheck(t, checkWorkflowRunners(file, data), file, []string{"later"}, "job")
}

func TestWorkflowRunnerLabelsReportInvalidMatrixAccess(t *testing.T) {
	for _, test := range []struct{ path, build string }{
		{"runner", "42"},
		{"labels[0]", "{labels: 42}"},
		{"labels[0]", "{labels: [true]}"},
	} {
		t.Run(test.path+" in "+test.build, func(t *testing.T) {
			const file = "paths.yml"
			data := `
jobs:
  build:
    runs-on: ${{ matrix.build.` + test.path + ` }}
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

func TestWorkflowRunnerLabelsBoundMatrixAllocations(t *testing.T) {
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
	data := []byte(fixture.String())
	allocations := testing.AllocsPerRun(3, func() {
		assertRunnerCheck(t, checkWorkflowRunners(file, data), file, []string{"build"}, "")
	})
	if allocations > 2_000 {
		t.Errorf("runner resolution allocated %.0f objects, want at most 2000", allocations)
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
	rows     func() []map[string]any
	nonLinux bool
}

func checkWorkflowRunners(file string, data []byte) runnerCheckResult {
	// Decode jobs separately so a bad shape cannot stop the scan.
	var workflow struct{ Jobs map[string]yaml.Node }
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		return runnerCheckResult{workflowError: err}
	}
	var result runnerCheckResult
	for _, name := range slices.Sorted(maps.Keys(workflow.Jobs)) {
		node := workflow.Jobs[name]
		check := jobRunnerCheck{
			report: func(field, detail string) {
				issue := runnerTypeError{file, name, field, detail}
				if !slices.Contains(result.typeErrors, issue) {
					result.typeErrors = append(result.typeErrors, issue)
				}
			},
		}
		var job struct {
			RunsOn   yaml.Node `yaml:"runs-on"`
			Strategy yaml.Node
		}
		if err := node.Decode(&job); err != nil {
			check.report("job", err.Error())
			continue
		}
		if job.RunsOn.Kind == 0 {
			continue
		}
		var value any
		if err := job.RunsOn.Decode(&value); err != nil {
			check.report("runs-on", err.Error())
			continue
		}
		check.rows = sync.OnceValue(func() []map[string]any {
			return check.matrixRows(job.Strategy)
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

func (check *jobRunnerCheck) runnerValue(value any, position runnerValuePosition, field string, resolveMatrix bool) {
	switch value := value.(type) {
	case string:
		if path := matrixRunnerPath(value); resolveMatrix && path != nil {
			for _, row := range check.rows() {
				if resolved, ok := matrixRunnerValue(row, path); ok {
					check.runnerValue(resolved, position, field, false)
				}
			}
		} else if position != runnerGroupValue && nonLinuxLabel.MatchString(value) {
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
			if group, ok := value["group"]; ok {
				check.runnerValue(group, runnerGroupValue, field+".group", resolveMatrix)
			}
			if labels, ok := value["labels"]; ok {
				check.runnerValue(labels, runnerLabelsValue, field+".labels", resolveMatrix)
			}
			return
		}
	}
	check.wrongType(field, string(position), value)
}

func matrixRunnerValue(row map[string]any, path []string) (any, bool) {
	var value any = row
	for _, key := range path {
		fields, _ := value.(map[string]any)
		var ok bool
		value, ok = fields[key]
		if !ok {
			return nil, false
		}
	}
	return value, true
}

func (check *jobRunnerCheck) matrixRows(strategyNode yaml.Node) []map[string]any {
	if strategyNode.Kind == 0 {
		return nil
	}
	var strategyValue any
	if err := strategyNode.Decode(&strategyValue); err != nil {
		check.report("strategy", err.Error())
		return nil
	}
	strategy, ok := strategyValue.(map[string]any)
	if !ok {
		if !isExpression(strategyValue) {
			check.wrongType("strategy", "a mapping", strategyValue)
		}
		return nil
	}
	value, ok := strategy["matrix"]
	if !ok || isExpression(value) {
		// A runtime matrix has no values to resolve from the workflow YAML.
		return nil
	}
	matrix, ok := value.(map[string]any)
	if !ok {
		check.wrongType("strategy.matrix", "a mapping", value)
		return nil
	}
	includes := check.matrixEntries(matrix, "include")
	excludes := check.matrixEntries(matrix, "exclude")
	delete(matrix, "include")
	delete(matrix, "exclude")
	if len(matrix) == 0 && len(includes) > 0 {
		return includes
	}

	rows := []map[string]any{{}}
	for axis, value := range matrix {
		values, ok := value.([]any)
		if !ok {
			if !isExpression(value) {
				check.wrongType("strategy.matrix."+axis, "a list", value)
			}
			// Keep the axis declared for include matching. Only lists supply static values.
			continue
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
			if _, ok := matrix[key]; ok {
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

func (check *jobRunnerCheck) matrixEntries(matrix map[string]any, key string) []map[string]any {
	value, ok := matrix[key]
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
			entries = append(entries, entry)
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

func matchesMatrix(row, filter map[string]any) bool {
	for key, value := range filter {
		if axis, ok := row[key]; !ok || !reflect.DeepEqual(axis, value) {
			return false
		}
	}
	return true
}

func TestReleasePublishesOnLinux(t *testing.T) {
	checkReleasePublishesOnLinux(t, readWorkflow(t, "release.yml"))

	t.Run("wrong-typed runs-on", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(workflowsDir, "release.yml"))
		if err != nil {
			t.Fatal(err)
		}
		original := string(data)
		modified := strings.Replace(original, "runs-on: ${{ matrix.runner }}", "runs-on: 42", 1)
		if modified == original {
			t.Fatal("expected to replace a runner value in the release workflow")
		}
		checkReleasePublishesOnLinux(t, decodeReleaseWorkflow(t, []byte(modified)))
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
