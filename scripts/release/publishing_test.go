package release_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"
)

func TestReleaseRequiresTrunk(t *testing.T) {
	workflow := readWorkflow(t, "release.yml")
	for _, name := range []string{"build", "build-binaries"} {
		job := workflow.Jobs[name]
		var needs string
		if err := job.Needs.Decode(&needs); err != nil || needs != "verify-tag" {
			t.Errorf("%s must depend on verify-tag, got %q (%v)", name, needs, err)
		}
	}
	verify := workflow.Jobs["verify-tag"]
	if len(verify.Steps) == 0 || verify.Steps[0].With["fetch-depth"] != "0" {
		t.Error("tag verification must check out the full trunk history")
	}
	for _, tc := range []struct {
		tag     string
		allowed bool
	}{
		{"v1.9.0", true},
		{"v1.10.0", true},
		{"v9.0.0", false},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			script := publishingStep(t, "verify-tag", "Verify trunk ancestry")
			repo := taggedReleaseRepo(t)
			runReleaseCommand(t, repo, "git", "checkout", "--detach", tc.tag)
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "TAG="+tc.tag)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.allowed {
				t.Fatalf("verification of %s: %v\n%s", tc.tag, err, out)
			}
			if !tc.allowed && !strings.Contains(string(out), "not on trunk") {
				t.Errorf("expected a trunk ancestry error, got %q", out)
			}
		})
	}
}

func TestReleaseLatestRequiresNewestStableTag(t *testing.T) {
	manifest := readWorkflow(t, "release.yml").Jobs["manifest"]
	if manifest.Concurrency.Group == "" || manifest.Concurrency.Queue != "max" || manifest.Concurrency.CancelInProgress {
		t.Error("manifest publication must use a shared queue")
	}
	foundMetadata := false
	for _, step := range manifest.Steps {
		if step.ID == "meta" {
			foundMetadata = strings.HasPrefix(step.Uses, "docker/metadata-action@")
			if step.With["flavor"] != "latest=false" {
				t.Error("metadata must disable automatic latest tagging")
			}
			if !slices.ContainsFunc(strings.Split(step.With["tags"], "\n"), publishesGitTag) {
				t.Error("metadata must publish the versioned image tag")
			}
			if !strings.Contains(step.With["tags"], "type=raw,value=latest,enable=${{ steps.latest.outputs.latest == 'true' }}") {
				t.Error("latest image tag must use the stable version decision")
			}
		}
	}
	if !foundMetadata {
		t.Error("manifest publication requires the Docker metadata action")
	}

	for _, tc := range []struct{ tag, latest string }{
		{"v1.10.0", "true"},
		{"v1.11.0-rc.1", "false"},
		{"v1.9.0", "false"},
		{"v1.10.0+build.1", "true"},
		{"v1.99.0+build-1", "false"},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			script := publishingStep(t, "manifest", "Check latest image tag")
			repo := taggedReleaseRepo(t)
			output := filepath.Join(repo, "output")
			scriptsDir, err := filepath.Abs("..")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(scriptsDir, filepath.Join(repo, "scripts")); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "TAG="+tc.tag, "GITHUB_OUTPUT="+output)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("check latest image tag: %v\n%s", err, out)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := strings.TrimSpace(string(data)), "latest="+tc.latest; got != want {
				t.Errorf("tag %s: got %q, want %q", tc.tag, got, want)
			}
		})
	}
}

// publishesGitTag reports whether a docker/metadata-action rule always tags the
// image with the pushed Git tag.
func publishesGitTag(rule string) bool {
	fields := strings.Split(rule, ",")
	for i, field := range fields {
		fields[i] = strings.TrimSpace(field)
	}
	slices.Sort(fields)
	fields = slices.DeleteFunc(fields, func(field string) bool { return field == "enable=true" })
	return slices.Equal(fields, []string{"event=tag", "type=ref"})
}

func TestReleaseActionsArePinned(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(workflowsDir, "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Uses  yaml.Node
			Steps []struct{ Uses yaml.Node }
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	sha := regexp.MustCompile(`@[0-9a-f]{40}$`)
	version := regexp.MustCompile(`^# v[0-9]+\.[0-9]+\.[0-9]+$`)
	check := func(job string, use yaml.Node) {
		if use.Kind != 0 && (!sha.MatchString(use.Value) || !version.MatchString(use.LineComment)) {
			t.Errorf("%s: %q must use a full commit SHA and a version comment", job, use.Value)
		}
	}
	for name, job := range workflow.Jobs {
		check(name, job.Uses)
		for _, step := range job.Steps {
			check(name, step.Uses)
		}
	}
}

// shellWords splits an instruction into words at unquoted whitespace and keeps
// the quotes and escapes in each word, as BuildKit does before it looks for
// heredocs.
func shellWords(instruction string) []string {
	var words []string
	var word strings.Builder
	var quote rune
	escaped := false
	for _, r := range instruction {
		switch {
		case escaped:
			escaped = false
		case quote != 0:
			if r == quote {
				quote = 0
			} else if r == '\\' && quote == '"' {
				escaped = true
			}
		case r == '\\':
			escaped = true
		case r == '\'' || r == '"':
			quote = r
		case unicode.IsSpace(r):
			if word.Len() > 0 {
				words = append(words, word.String())
				word.Reset()
			}
			continue
		}
		word.WriteRune(r)
	}
	if word.Len() > 0 {
		words = append(words, word.String())
	}
	return words
}

// delimiter removes quotes and escaping backslashes from a heredoc word, as the
// shell does. Inside single quotes every character is literal, so <<'END\DOC'
// ends at END\DOC. Inside double quotes a backslash escapes only $, `, " and \,
// so <<"A\B" ends at A\B. Outside quotes it escapes any character, so <<\EOF
// ends at EOF.
func delimiter(word string) string {
	var out strings.Builder
	var quote rune
	escaped := false
	for _, r := range word {
		switch {
		case escaped:
			if quote == '"' && !strings.ContainsRune("$`\"\\", r) {
				out.WriteRune('\\')
			}
			out.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				out.WriteRune(r)
			}
		case r == '\\':
			escaped = true
		case quote == '"' && r == '"':
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// instructions splits a Dockerfile into the fields of each instruction. It drops
// comments and heredoc bodies and joins continued lines. A heredoc opens at a
// word of a RUN, COPY or ADD instruction that starts with <<, or with a file
// descriptor number and <<, as in BuildKit. Its delimiter is the rest of the
// word after the shell's quote removal.
func instructions(dockerfile string) [][]string {
	type heredoc struct {
		end  string
		tabs bool
	}
	opening := regexp.MustCompile(`^[0-9]*<<(-?)([^<]+)$`)
	var parsed [][]string
	var bodies []heredoc
	instruction := ""
	for line := range strings.Lines(dockerfile) {
		line = strings.TrimRight(line, "\r\n")
		if len(bodies) > 0 {
			if bodies[0].tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == bodies[0].end {
				bodies = bodies[1:]
			}
			continue
		}
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		part, continued := strings.CutSuffix(text, "\\")
		instruction += part + " "
		if continued {
			continue
		}
		fields := strings.Fields(instruction)
		if slices.Contains([]string{"RUN", "COPY", "ADD"}, strings.ToUpper(fields[0])) {
			for _, word := range shellWords(instruction) {
				if match := opening.FindStringSubmatch(word); match != nil {
					bodies = append(bodies, heredoc{end: delimiter(match[2]), tabs: match[1] != ""})
				}
			}
		}
		parsed = append(parsed, fields)
		instruction = ""
	}
	return parsed
}

// baseImages lists the images that a Dockerfile's stages start from, leaving
// out scratch and earlier stages. Keywords and stage names ignore case.
func baseImages(dockerfile string) []string {
	var images []string
	stages := map[string]bool{"scratch": true}
	for _, fields := range instructions(dockerfile) {
		if !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		fields = slices.DeleteFunc(fields[1:], func(field string) bool { return strings.HasPrefix(field, "--") })
		if len(fields) == 0 {
			continue
		}
		if !stages[strings.ToLower(fields[0])] {
			images = append(images, fields[0])
		}
		if len(fields) == 3 && strings.EqualFold(fields[1], "AS") {
			stages[strings.ToLower(fields[2])] = true
		}
	}
	return images
}

func TestBaseImages(t *testing.T) {
	const dockerfile = `# FROM comment
FROM --platform=$BUILDPLATFORM golang:1 AS Build
RUN echo \
  from a command
from build as test
  From \
  # a comment inside an instruction

  certs:2 as certs
# a comment ends at its newline \
FROM tools:4
RUN <<'PY' python3 - && cat <<-END
from pathlib import Path
PY
from tabs
	END
FROM scratch
RUN cat <<<"$VALUE"
from runtime:3
RUN echo '<<EOF' "marker<<EOF"
FROM quoted:5
RUN cat <<END-SCRIPT
FROM hidden:6
END-SCRIPT
FROM dashed:7
RUN cat <<\EOF 3<<FD
FROM escaped:8
EOF
FROM descriptor:9
FD
FROM after:10
RUN cat <<'END\DOC'
FROM single:11
END\DOC
FROM kept:12
RUN cat <<"A\B"
FROM double:13
A\B
FROM last:14
`
	if got, want := baseImages(dockerfile), []string{"golang:1", "certs:2", "tools:4", "runtime:3", "quoted:5", "dashed:7", "after:10", "kept:12", "last:14"}; !slices.Equal(got, want) {
		t.Errorf("base images = %q, want %q", got, want)
	}
}

func TestReleaseToolchainMatchesPinnedBuilder(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^go (1\.27\.[0-9]+)$`).FindSubmatch(mod)
	if len(version) == 0 {
		t.Error("go.mod must specify a Go 1.27 patch version")
	}
	dockerfile, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	golang := regexp.MustCompile(`(?:^|/)golang[:@](.*)`)
	builders := 0
	for _, image := range baseImages(string(dockerfile)) {
		if !digest.MatchString(image) {
			t.Errorf("base image %q must use a digest", image)
		}
		tag := golang.FindStringSubmatch(image)
		if tag == nil {
			continue
		}
		builders++
		if len(version) != 0 && !strings.HasPrefix(tag[1], string(version[1])+"-") && !strings.HasPrefix(tag[1], string(version[1])+"@") {
			t.Errorf("builder %q must use Go %s from go.mod", image, version[1])
		}
	}
	if builders == 0 {
		t.Error("Dockerfile must build with a golang image")
	}
	for _, name := range []string{"ci.yml", "release.yml"} {
		for job, steps := range readWorkflow(t, name).Jobs {
			for _, step := range steps.Steps {
				if strings.HasPrefix(step.Uses, "actions/setup-go@") && step.With["go-version-file"] != "go.mod" {
					t.Errorf("%s job %s must install Go from go.mod", name, job)
				}
			}
		}
	}
}

func TestBufSetupUsesJobToken(t *testing.T) {
	for _, step := range readWorkflow(t, "ci.yml").Jobs["buf-breaking"].Steps {
		if strings.HasPrefix(step.Uses, "bufbuild/buf-setup-action@") {
			if step.With["github_token"] != "${{ github.token }}" {
				t.Error("Buf setup must use the job token for GitHub API requests")
			}
			return
		}
	}
	t.Fatal("missing Buf setup in buf-breaking")
}

func TestReleaseRerunPreservesPublishedAssets(t *testing.T) {
	scriptsDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, archive string
		checksum      bool
		wantUpload    []string
		lookupError   string
		wantError     string
	}{
		{name: "missing assets", wantUpload: []string{"archive.tar.gz", "archive.tar.gz.sha256"}},
		{name: "partial release", archive: "archive content", wantUpload: []string{"archive.tar.gz.sha256"}},
		{name: "identical release", archive: "archive content", checksum: true},
		{name: "different archive", archive: "published content", wantError: "archive.tar.gz differs"},
		{name: "release lookup unavailable", lookupError: "release", wantError: "Could not look up the GitHub Release"},
		{name: "asset lookup unavailable", lookupError: "assets", wantError: "Could not list published assets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			published := filepath.Join(dir, "published")
			runnerTemp := filepath.Join(dir, "runner")
			for _, path := range []string{published, runnerTemp} {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.archive != "" {
				writeReleaseFixture(t, filepath.Join(published, "archive.tar.gz"), tc.archive, 0o644)
			}
			if tc.checksum {
				writeReleaseFixture(t, filepath.Join(published, "archive.tar.gz.sha256"), "checksum", 0o644)
			}
			writeReleaseFixture(t, filepath.Join(dir, "archive.tar.gz"), "archive content", 0o644)
			writeReleaseFixture(t, filepath.Join(dir, "archive.tar.gz.sha256"), "checksum", 0o644)
			writeReleaseFixture(t, filepath.Join(dir, "gh"), `#!/bin/bash
set -euo pipefail
case "$1 $2" in
  'api --paginate')
    case "$3" in
      "repos/$GITHUB_REPOSITORY/releases")
        [[ "$LOOKUP_ERROR" != release ]] || exit 1
        echo 123
        ;;
      "repos/$GITHUB_REPOSITORY/releases/123/assets")
        [[ "$LOOKUP_ERROR" != assets ]] || exit 1
        for asset in "$PUBLISHED"/*; do
          [[ ! -f "$asset" ]] || basename "$asset"
        done
        ;;
      *) exit 2 ;;
    esac
    ;;
  'release download')
    [[ "$4" == --pattern && "$6" == --dir ]]
    cp "$PUBLISHED/$5" "$7/"
    ;;
  'release upload')
    shift 3
    for asset in "$@"; do printf '%s\n' "${asset##*/}"; done > "$PUBLISHED/uploaded"
    ;;
  *) exit 2 ;;
esac
`, 0o755)
			if err := os.Symlink(scriptsDir, filepath.Join(dir, "scripts")); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				job, name  string
				wantUpload []string
			}{
				{job: "check-assets", name: "Compare published assets"},
				{job: "gh-release", name: "Create or update release", wantUpload: tc.wantUpload},
			} {
				script := strings.ReplaceAll(publishingStep(t, step.job, step.name), "/tmp/binaries", "$PWD")
				cmd := exec.Command("bash", "-c", script)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
					"REF_NAME=v1.0.0", "PUBLISHED="+published, "RUNNER_TEMP="+runnerTemp,
					"GITHUB_REPOSITORY=alternet-dev/wavefront", "LOOKUP_ERROR="+tc.lookupError)
				out, err := cmd.CombinedOutput()
				if (err != nil) != (tc.wantError != "") {
					t.Fatalf("%s: %v\n%s", step.job, err, out)
				}
				if !strings.Contains(string(out), tc.wantError) {
					t.Errorf("%s: expected %q, got %q", step.job, tc.wantError, out)
				}
				data, err := os.ReadFile(filepath.Join(published, "uploaded"))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if got := strings.Fields(string(data)); !slices.Equal(got, step.wantUpload) {
					t.Errorf("%s uploaded %v, want %v", step.job, got, step.wantUpload)
				}
				if left, err := os.ReadDir(runnerTemp); err != nil || len(left) != 0 {
					t.Errorf("%s left %v in RUNNER_TEMP (%v)", step.job, left, err)
				}
			}
		})
	}
}

func publishingStep(t *testing.T, job, name string) string {
	t.Helper()
	for _, step := range readWorkflow(t, "release.yml").Jobs[job].Steps {
		if step.Name == name {
			return step.Run
		}
	}
	t.Fatalf("missing %q step in %s", name, job)
	return ""
}

func taggedReleaseRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runReleaseCommand(t, repo, "git", "init", "--quiet", "--initial-branch=trunk")
	runReleaseCommand(t, repo, "git", "config", "user.name", "Release Test")
	runReleaseCommand(t, repo, "git", "config", "user.email", "release-test@example.com")
	runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "Maintenance release")
	runReleaseCommand(t, repo, "git", "tag", "v1.9.0")
	runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "Stable release")
	runReleaseCommand(t, repo, "git", "update-ref", "refs/remotes/origin/trunk", "HEAD")
	runReleaseCommand(t, repo, "git", "tag", "-am", "Stable release", "v1.10.0")
	for _, tag := range []string{"v1.10.0+build.1", "v1.11.0-rc.1", "v1.99.0+build-1", "version"} {
		runReleaseCommand(t, repo, "git", "tag", tag)
	}
	runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "Outside trunk")
	runReleaseCommand(t, repo, "git", "tag", "v9.0.0")
	return repo
}
