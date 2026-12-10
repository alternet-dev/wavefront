package release_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const verifiedReleaseTag = "${{ needs.verify-tag.outputs.tag }}"
const verifiedReleaseCommit = "${{ needs.verify-tag.outputs.commit }}"

func TestReleaseUsesTrunkWorkflow(t *testing.T) {
	workflow := readWorkflow(t, releaseWorkflowFile)
	var events map[string]struct{ Types []string }
	if err := workflow.On.Decode(&events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !slices.Equal(events["repository_dispatch"].Types, []string{"publish-release"}) {
		t.Error("release must use a publish-release repository dispatch so GitHub loads the workflow from trunk")
	}
	verify := workflow.Jobs["verify-tag"]
	for _, step := range verify.Steps {
		if step.Name == "Verify trunk ancestry" && step.Env["TAG"] == "${{ github.event.client_payload.tag }}" {
			return
		}
	}
	t.Error("tag verification must read the dispatch payload")
}

func TestLegacyReleaseWorkflowIsRetired(t *testing.T) {
	workflow := readWorkflow(t, "release.yml")
	var events map[string]yaml.Node
	if err := workflow.On.Decode(&events); err != nil {
		t.Fatal(err)
	}
	if _, manual := events["workflow_dispatch"]; !manual || len(events) != 1 {
		t.Error("the retained legacy workflow must have only a manual trigger")
	}
	if len(workflow.Jobs) != 1 {
		t.Fatal("the legacy workflow must only report its retirement")
	}
	retired := workflow.Jobs["retired"]
	if len(retired.Steps) != 1 || retired.Steps[0].Uses != "" {
		t.Fatal("the retired workflow must only run its retirement notice")
	}
	cmd := exec.Command("bash", "-c", retired.Steps[0].Run)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "Publish release") {
		t.Fatalf("expected an error directing operators to Publish release, got %v\n%s", err, out)
	}
}

func TestReleaseRequiresLegacyWorkflowDisabled(t *testing.T) {
	const stepName = "Confirm legacy release workflow is disabled"
	verify := readWorkflow(t, releaseWorkflowFile).Jobs["verify-tag"]
	if verify.Permissions["actions"] != "read" {
		t.Error("cutover verification requires read access to workflow state")
	}
	script := publishingStep(t, "verify-tag", stepName)
	for _, step := range verify.Steps {
		if step.Name == stepName && step.Env["GH_TOKEN"] != "${{ github.token }}" {
			t.Error("cutover verification must use the job token")
		}
	}

	for _, tc := range []struct{ name, state, status, wantError string }{
		{"disabled", "disabled_manually", "0", ""},
		{"active", "active", "0", "Disable the legacy Release workflow"},
		{"deleted", "deleted", "0", "Disable the legacy Release workflow"},
		{"unavailable", "", "1", "Could not verify the legacy Release workflow state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeReleaseFixture(t, filepath.Join(dir, "gh"), `#!/bin/bash
if [[ "$*" != 'api repos/alternet-dev/wavefront/actions/workflows/release.yml --jq .state' ]]; then
  exit 2
fi
printf '%s\n' "$LEGACY_STATE"
exit "$API_STATUS"
`, 0o755)
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_REPOSITORY=alternet-dev/wavefront", "LEGACY_STATE="+tc.state, "API_STATUS="+tc.status)
			out, err := cmd.CombinedOutput()
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("expected publishing to proceed, got %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.wantError) {
				t.Fatalf("expected publishing to stop with %q, got %v\n%s", tc.wantError, err, out)
			}
		})
	}
}

func TestReleaseBuildsVerifiedSourceWithTrunkToolchain(t *testing.T) {
	workflow := readWorkflow(t, releaseWorkflowFile)
	for _, jobName := range []string{"build", "build-binaries"} {
		t.Run(jobName, func(t *testing.T) {
			source, toolchain := false, false
			for _, step := range workflow.Jobs[jobName].Steps {
				switch {
				case strings.HasPrefix(step.Uses, "actions/checkout@"):
					source = source || (step.With["ref"] == verifiedReleaseCommit && step.With["path"] == "source")
				case strings.HasPrefix(step.Uses, "docker/build-push-action@"):
					toolchain = step.With["context"] == "./source" && step.With["file"] == "./Dockerfile"
				case strings.HasPrefix(step.Uses, "actions/setup-go@"):
					toolchain = step.With["go-version-file"] == "go.mod" && step.With["cache-dependency-path"] == "source/go.sum"
				}
			}
			if !source || !toolchain {
				t.Error("build must use the verified source commit and the toolchain from the trunk workflow checkout")
			}
		})
	}
}

func TestReleaseRequiresTrunk(t *testing.T) {
	workflow := readWorkflow(t, releaseWorkflowFile)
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
		name, tag, ref, wantError string
	}{
		{"maintenance", "v1.9.0", "refs/heads/trunk", ""},
		{"annotated", "v1.10.0", "refs/heads/trunk", ""},
		{"lightweight", "v1.8.0", "refs/heads/trunk", "annotated tag"},
		{"unmerged", "v9.0.0", "refs/heads/trunk", "not on trunk"},
		{"missing", "v8.0.0", "refs/heads/trunk", "annotated tag"},
		{"invalid", "refs/heads/trunk", "refs/heads/trunk", "expected a version tag"},
		{"image tag too long", "v1.0.0+" + strings.Repeat("a", 120), "refs/heads/trunk", "128 characters"},
		{"other workflow ref", "v1.10.0", "refs/heads/maintenance", "must run from trunk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := publishingStep(t, "verify-tag", "Verify trunk ancestry")
			repo := taggedReleaseRepo(t)
			runReleaseCommand(t, repo, "git", "checkout", "--detach", "refs/remotes/origin/trunk")
			output := filepath.Join(repo, "output")
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "TAG="+tc.tag, "GITHUB_REF="+tc.ref, "GITHUB_OUTPUT="+output)
			out, err := cmd.CombinedOutput()
			if tc.wantError != "" {
				if err == nil || !strings.Contains(string(out), tc.wantError) {
					t.Fatalf("verification of %s: expected %q, got %v\n%s", tc.tag, tc.wantError, err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("verification of %s: %v\n%s", tc.tag, err, out)
			}
			resolve := exec.Command("git", "rev-parse", "refs/tags/"+tc.tag+"^{commit}")
			resolve.Dir = repo
			commit, err := resolve.Output()
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if want := "tag=" + tc.tag + "\ncommit=" + string(commit); !strings.HasPrefix(string(data), want) {
				t.Errorf("verification output = %q, want prefix %q", data, want)
			}
			if want := "tag_object=" + releaseTagObject(t, repo, tc.tag); !slices.Contains(strings.Split(string(data), "\n"), want) {
				t.Errorf("verification output = %q, want %q", data, want)
			}
		})
	}
}

func TestReleaseLatestRequiresNewestStableTag(t *testing.T) {
	manifest := readWorkflow(t, releaseWorkflowFile).Jobs["manifest"]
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
			if !strings.Contains(step.With["tags"], "type=raw,value=latest,enable=${{ steps.latest.outputs.latest == 'true' }}") {
				t.Error("latest image tag must use the stable version decision")
			}
			if !strings.Contains(step.With["tags"], "type=raw,value=${{ needs.verify-tag.outputs.image_tag }}") {
				t.Error("versioned image metadata must use the validated image tag")
			}
		}
	}
	if !foundMetadata {
		t.Error("manifest publication requires the Docker metadata action")
	}

	for _, tc := range []struct {
		name, tag, latest, verifiedTag string
		advanceTrunk                   bool
		replaceAnnotation              bool
	}{
		{name: "newest stable", tag: "v1.10.0", latest: "true"},
		{name: "release candidate", tag: "v1.11.0-rc.1", latest: "false"},
		{name: "older maintenance", tag: "v1.9.0", latest: "false"},
		{name: "older dispatch rerun", tag: "v1.10.0", latest: "false", advanceTrunk: true},
		{name: "stable with build metadata", tag: "v1.10.0+build.1", latest: "true"},
		{name: "hyphenated build metadata", tag: "v1.99.0+build-1", latest: "false"},
		{name: "tag changed after verification", tag: "v1.10.0", verifiedTag: "v1.9.0"},
		{name: "annotation changed after verification", tag: "v1.10.0", replaceAnnotation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := publishingStep(t, "manifest", "Check latest image tag")
			repo := taggedReleaseRepo(t)
			output := filepath.Join(repo, "output")
			verifiedTag := tc.verifiedTag
			if verifiedTag == "" {
				verifiedTag = tc.tag
			}
			tagObject := releaseTagObject(t, repo, verifiedTag)
			if tc.advanceTrunk {
				runReleaseCommand(t, repo, "git", "checkout", "--detach", tc.tag+"^{commit}")
				runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "New trunk commit")
				runReleaseCommand(t, repo, "git", "tag", "-am", "New stable release", "v1.12.0")
				runReleaseCommand(t, repo, "git", "push", "origin", "HEAD:refs/heads/trunk", "refs/tags/v1.12.0")
				runReleaseCommand(t, repo, "git", "update-ref", "refs/remotes/origin/trunk", tc.tag+"^{commit}")
				runReleaseCommand(t, repo, "git", "tag", "-d", "v1.12.0")
			}
			if tc.replaceAnnotation {
				prepareReleaseAnnotation(t, repo, tc.tag, tagObject)
				runReleaseCommand(t, repo, "git", "--git-dir=origin.git", "update-ref", "refs/tags/"+tc.tag, "refs/tags/replacement")
			}
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "TAG="+tc.tag, "TAG_OBJECT="+tagObject, "GITHUB_OUTPUT="+output)
			out, err := cmd.CombinedOutput()
			if tc.latest == "" {
				if err == nil || !strings.Contains(string(out), "no longer matches the verified tag object") {
					t.Fatalf("expected the changed tag to fail, got %v\n%s", err, out)
				}
				return
			}
			if err != nil {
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

func TestReleaseImageTagsDoNotCollide(t *testing.T) {
	script := publishingStep(t, "verify-tag", "Verify trunk ancestry")
	repo := taggedReleaseRepo(t)
	output := filepath.Join(repo, "output")
	for _, tc := range []struct{ gitTag, imageTag string }{
		{"v1.10.0", "v1.10.0"},
		{"v1.10.0+build.1", "git-v1.10.0_plus_build.1"},
		{"v1.10.0-build.1", "v1.10.0-build.1"},
		{"v1.10.0_plus_build.1", "v1.10.0_plus_build.1"},
		{"v1.10.0@rc.1", "git-v1.10.0_at_rc.1"},
		{"v1.10.0_+build.1", "git-v1.10.0___plus_build.1"},
	} {
		t.Run(tc.gitTag, func(t *testing.T) {
			t.Setenv("TAG", tc.gitTag)
			t.Setenv("GITHUB_REF", "refs/heads/trunk")
			t.Setenv("GITHUB_OUTPUT", output)
			writeReleaseFixture(t, output, "", 0o644)
			runReleaseCommand(t, repo, "bash", "-c", script)
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(strings.Split(string(data), "\n"), "image_tag="+tc.imageTag) {
				t.Errorf("expected image tag %q, got %q", tc.imageTag, data)
			}
		})
	}
}

func TestReleaseAssetsGateManifestPublication(t *testing.T) {
	jobs := readWorkflow(t, releaseWorkflowFile).Jobs
	manifestNeeds := jobs["manifest"].Needs
	var needs []string
	if err := manifestNeeds.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(needs, "gh-release") || jobs["manifest"].If != "" {
		t.Error("image tags must only be pushed after the GitHub Release job completes")
	}
	queue := jobs["gh-release"].Concurrency
	if !strings.Contains(queue.Group, verifiedReleaseTag) || queue.Queue != "max" || queue.CancelInProgress {
		t.Errorf("dispatches for the same tag must serialize GitHub Release lookup and uploads, got %+v", queue)
	}
}

func TestReleaseActionsArePinned(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(workflowsDir, releaseWorkflowFile))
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
	images := regexp.MustCompile(`(?m)^FROM (\S+)`).FindAllSubmatch(dockerfile, -1)
	if len(images) != 2 {
		t.Fatalf("expected builder and runtime base images, got %d", len(images))
	}
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	for _, image := range images {
		if !digest.Match(image[1]) {
			t.Errorf("base image %q must use a digest", image[1])
		}
	}
	if len(version) != 0 && !strings.HasPrefix(string(images[0][1]), "golang:"+string(version[1])+"-") {
		t.Errorf("builder %q must use Go %s from go.mod", images[0][1], version[1])
	}
	for _, name := range []string{"ci.yml", releaseWorkflowFile} {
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
	for _, tc := range []struct {
		name, archive     string
		checksum          bool
		wantUpload        []string
		wantError         string
		lookupError       string
		moveRemoteTag     bool
		firstRelease      bool
		replaceAnnotation bool
	}{
		{name: "annotation changed before first release", firstRelease: true, replaceAnnotation: true, wantError: "no longer matches the verified tag object"},
		{name: "missing assets", wantUpload: []string{"archive.tar.gz", "archive.tar.gz.sha256"}},
		{name: "partial release", archive: "archive content", wantUpload: []string{"archive.tar.gz.sha256"}},
		{name: "identical release", archive: "archive content", checksum: true},
		{name: "different archive", archive: "published content", wantError: "archive.tar.gz differs"},
		{name: "release lookup unavailable", lookupError: "release", wantError: "Could not look up the GitHub Release"},
		{name: "asset lookup unavailable", lookupError: "assets", wantError: "Could not list published assets"},
		{name: "remote tag changes during asset check", moveRemoteTag: true, wantError: "no longer matches the verified tag object"},
		{name: "annotation changes during asset check", replaceAnnotation: true, wantError: "no longer matches the verified tag object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taggedReleaseRepo(t)
			tagObject := releaseTagObject(t, dir, "v1.10.0")
			if tc.replaceAnnotation {
				prepareReleaseAnnotation(t, dir, "v1.10.0", tagObject)
			}
			published := filepath.Join(dir, "published")
			if err := os.Mkdir(published, 0o755); err != nil {
				t.Fatal(err)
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
replace_annotation() {
  if [[ "$REPLACE_ANNOTATION" == true ]]; then
    git --git-dir="$PWD/origin.git" update-ref "refs/tags/$REF_NAME" refs/tags/replacement
  fi
}
list_assets() {
  if [[ "$MOVE_REMOTE_TAG" == true ]]; then
    git --git-dir="$PWD/origin.git" update-ref "refs/tags/$REF_NAME" 'refs/tags/v1.9.0'
  fi
  replace_annotation
  for asset in "$PUBLISHED"/*; do
    [[ ! -f "$asset" ]] || basename "$asset"
  done
}
case "$1 $2" in
  'release view')
    [[ -z "$LOOKUP_ERROR" ]] || exit 1
    list_assets
    ;;
  'api --paginate')
    case "$3" in
      "repos/$GITHUB_REPOSITORY/releases")
        [[ "$LOOKUP_ERROR" != release ]] || exit 1
        if [[ "$FIRST_RELEASE" == true ]]; then
          replace_annotation
        else
          echo 123
        fi
        ;;
      "repos/$GITHUB_REPOSITORY/releases/123/assets")
        [[ "$LOOKUP_ERROR" != assets ]] || exit 1
        list_assets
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
  'release create') touch "$PUBLISHED/created" ;;
  *) exit 2 ;;
esac
`, 0o755)
			script := strings.NewReplacer("/tmp/binaries", "$PWD", "/tmp/release-notes.md", `"$PWD/release-notes.md"`).
				Replace(publishingStep(t, "gh-release", "Create or update release"))
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"REF_NAME=v1.10.0", "TAG_OBJECT="+tagObject, "PUBLISHED="+published,
				"RUNNER_TEMP="+dir, "GITHUB_REPOSITORY=alternet-dev/wavefront", "GITHUB_SERVER_URL=https://github.com",
				"LOOKUP_ERROR="+tc.lookupError, fmt.Sprintf("MOVE_REMOTE_TAG=%t", tc.moveRemoteTag),
				fmt.Sprintf("FIRST_RELEASE=%t", tc.firstRelease), fmt.Sprintf("REPLACE_ANNOTATION=%t", tc.replaceAnnotation))
			out, err := cmd.CombinedOutput()
			if (err != nil) != (tc.wantError != "") {
				t.Fatalf("release publication: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), tc.wantError) {
				t.Errorf("expected %q, got %q", tc.wantError, out)
			}
			if _, err := os.Stat(filepath.Join(published, "created")); !os.IsNotExist(err) {
				t.Errorf("existing or unverified release must not be created, got %v", err)
			}
			data, err := os.ReadFile(filepath.Join(published, "uploaded"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if got := strings.Fields(string(data)); !slices.Equal(got, tc.wantUpload) {
				t.Errorf("uploaded %v, want %v", got, tc.wantUpload)
			}
		})
	}
}

func prepareReleaseAnnotation(t *testing.T, repo, tag, original string) {
	t.Helper()
	ref := "refs/tags/" + tag
	runReleaseCommand(t, repo, "git", "tag", "-fam", "Updated release annotation", tag, ref+"^{commit}")
	runReleaseCommand(t, repo, "git", "--git-dir=origin.git", "fetch", "--no-tags", ".", ref+":refs/tags/replacement")
	runReleaseCommand(t, repo, "git", "update-ref", ref, original)
}

func releaseTagObject(t *testing.T, repo, tag string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "refs/tags/"+tag+"^{tag}")
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func publishingStep(t *testing.T, job, name string) string {
	t.Helper()
	for _, step := range readWorkflow(t, releaseWorkflowFile).Jobs[job].Steps {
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
	runReleaseCommand(t, repo, "git", "tag", "-am", "Maintenance release", "v1.9.0")
	runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "Stable release")
	runReleaseCommand(t, repo, "git", "update-ref", "refs/remotes/origin/trunk", "HEAD")
	runReleaseCommand(t, repo, "git", "tag", "-am", "Stable release", "v1.10.0")
	for _, tag := range []string{
		"v1.10.0+build.1", "v1.10.0-build.1", "v1.10.0_plus_build.1", "v1.10.0@rc.1",
		"v1.10.0_+build.1", "v1.11.0-rc.1", "v1.99.0+build-1", "version",
	} {
		runReleaseCommand(t, repo, "git", "tag", "-am", "Release", tag)
	}
	runReleaseCommand(t, repo, "git", "tag", "v1.8.0")
	runReleaseCommand(t, repo, "git", "commit", "--quiet", "--allow-empty", "-m", "Outside trunk")
	runReleaseCommand(t, repo, "git", "tag", "-am", "Outside trunk", "v9.0.0")
	runReleaseCommand(t, repo, "git", "init", "--quiet", "--bare", filepath.Join(repo, "origin.git"))
	runReleaseCommand(t, repo, "git", "remote", "add", "origin", filepath.Join(repo, "origin.git"))
	runReleaseCommand(t, repo, "git", "push", "origin", "refs/remotes/origin/trunk:refs/heads/trunk", "--tags")
	scriptsDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(scriptsDir, filepath.Join(repo, "scripts")); err != nil {
		t.Fatal(err)
	}
	return repo
}
