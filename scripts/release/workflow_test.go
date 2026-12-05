package release_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestTapPublicationRequiresHostedRelease(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the tap publication test", tool)
		}
	}

	data, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			RepositoryDispatch struct{ Types []string } `yaml:"repository_dispatch"`
		}
		Jobs map[string]struct {
			Steps []struct{ Name, Run string }
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	types := workflow.On.RepositoryDispatch.Types
	if len(types) != 1 || types[0] != "macos-release-uploaded" {
		t.Errorf("expected the release workflow to listen for the macOS upload, got %v", types)
	}
	var gate string
	for _, step := range workflow.Jobs["update-tap"].Steps {
		if step.Name == "Verify hosted release" {
			gate = step.Run
		}
		if step.Name == "Publish formula to homebrew-tap" {
			break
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
      printf '{"workflow_runs":[{"id":123,"status":"completed"}]}\n'
    else
      printf '{"workflow_runs":[]}\n'
    fi ;;
  *"/runs/123/jobs")
    printf '{"jobs":%s}\n' "$RELEASE_JOBS" ;;
  *) exit 1 ;;
esac
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TAG", "v2.0@rc1")
	t.Setenv("COMMIT", strings.Repeat("a", 40))
	t.Setenv("REPO", "alternet-dev/wavefront")

	const successfulJobs = `[{"name":"manifest","conclusion":"success"},{"name":"gh-release","conclusion":"success"}]`
	for _, test := range []struct {
		name, jobs, wantError string
	}{
		{name: "successful release", jobs: successfulJobs},
		{name: "no matching run", wantError: "No tag-push release run"},
		{name: "failed image manifest", jobs: `[{"name":"manifest","conclusion":"failure"},{"name":"gh-release","conclusion":"success"}]`, wantError: "Both manifest and gh-release must succeed"},
		{name: "failed GitHub release", jobs: `[{"name":"manifest","conclusion":"success"},{"name":"gh-release","conclusion":"failure"}]`, wantError: "Both manifest and gh-release must succeed"},
		{name: "tag moved", jobs: successfulJobs, wantError: "Tag commit changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			commit := os.Getenv("COMMIT")
			if test.name == "tag moved" {
				commit = strings.Repeat("b", 40)
			}
			t.Setenv("CHECKOUT_COMMIT", commit)
			t.Setenv("RELEASE_JOBS", test.jobs)
			out, err := exec.Command("bash", "-c", gate).CombinedOutput()
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("expected tap publication to proceed, got %v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(string(out), test.wantError) {
				t.Fatalf("expected tap publication to fail with %q, got %v\n%s", test.wantError, err, out)
			}
		})
	}
}
