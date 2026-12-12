package bundlegen_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundlegen"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func lifecycleOpenAPI(t *testing.T, version, route string) string {
	t.Helper()
	path, err := json.Marshal(route)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(sampleOpenAPI, "2026-05-17", version, 1)
	body = strings.Replace(body, `"/v3/echo"`, string(path), 1)
	body = strings.Replace(body, `"responses": {`, `"responses": {
          "409": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoReply"}}}},`, 1)
	return writeOpenAPI(t, body)
}

func addLifecycleLayer(t *testing.T, dir, version, route string) {
	t.Helper()
	if err := bundlegen.Add(lifecycleOpenAPI(t, version, route), dir, false); err != nil {
		t.Fatalf("Add %s: %v", version, err)
	}
}

func readLifecycleFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestLifecycleRetirePreservesSelectorRoutingAndComments(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{"1.0.0", "2.0.0", "3.0.0"} {
		addLifecycleLayer(t, dir, v, "/v3/echo")
	}
	bundletest.WriteResolution(t, dir, `# Resolution header
version: 1 # schema comment
overrides:
  # Scoped route
  - contract_version: '2.0.0'
    tenant: partner # tenant comment
    profile: mobile
    cohort: pilot
    route: {target: partner-backend}
  - contract_version: "2.0.0" # error override
    transform:
      error_responses:
        "409":
          - optionalize: {field: note} # error operation
# Resolution footer
`)
	if err := bundlegen.Retire(dir, "1.0.0"); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	raw := readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))
	for _, preserved := range []string{
		"# Resolution header", "# schema comment", "# Scoped route", "tenant: partner # tenant comment",
		"profile: mobile", "cohort: pilot", "route: {target: partner-backend}",
		"contract_version: '2.0.0'", "# error override", "# error operation", "# Resolution footer",
	} {
		if !bytes.Contains(raw, []byte(preserved)) {
			t.Errorf("resolution lost %q", preserved)
		}
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatalf("Load after Retire: %v", err)
	}
	scoped, _ := b.Lookup("/v3/echo", "POST", "2.0.0", bundle.Selectors{Tenant: "partner", Profile: "mobile", Cohort: "pilot"})
	if scoped == nil || scoped.Target() != "partner-backend" {
		t.Error("matching selectors did not select the partner route")
	}
	for _, selectors := range []bundle.Selectors{
		{Tenant: "other", Profile: "mobile", Cohort: "pilot"},
		{Tenant: "partner", Profile: "web", Cohort: "pilot"},
		{Tenant: "partner", Profile: "mobile", Cohort: "stable"},
		{},
	} {
		fallback, _ := b.Lookup("/v3/echo", "POST", "2.0.0", selectors)
		if fallback == nil || fallback.Target() != "" || len(fallback.ErrorResponseOps(409)) != 1 {
			t.Errorf("fallback route or error transform changed for selectors %+v", selectors)
		}
	}
}

func TestLifecycleRemoveAfterRetire(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	bundletest.WriteResolution(t, dir, `version: 1
overrides:
  - contract_version: "2.0.0" # keep this route
    route: {target: backend}
`)
	if err := bundlegen.Retire(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("Load after Remove: %v", err)
	}
	raw := readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))
	if !bytes.Contains(raw, []byte("# keep this route")) || !bytes.Contains(raw, []byte("route: {target: backend}")) ||
		bytes.Contains(raw, []byte("1.0.0")) {
		t.Error("Remove did not preserve the other override and delete the retired override")
	}
}

func TestLifecycleInterruptedRemoval(t *testing.T) {
	dir := t.TempDir()
	const old, current, route = "1.0.0", "2.0.0", "/v3/echo"
	addLifecycleLayer(t, dir, old, route)
	addLifecycleLayer(t, dir, current, route)
	const original = `version: 1
overrides:
  - contract_version: 1.0.0
    tenant: partner
    route: {target: legacy}
  - contract_version: 2.0.0
    tenant: partner
    route: {target: current}
`
	const revised = `version: 1
overrides:
  - contract_version: 2.0.0
    tenant: partner
    route: {target: current}
`
	bundletest.WriteResolution(t, dir, original)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, revised)
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), []byte(revised)); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	selectors := bundle.Selectors{Tenant: "partner"}
	if c, ok := b.Lookup(route, "POST", old, selectors); !ok || c.Target() != "legacy" {
		t.Error("before the layer move, the old version must keep its selector-scoped route")
	}
	if err := os.Rename(filepath.Join(dir, old), filepath.Join(stage, "layer")); err != nil {
		t.Fatal(err)
	}
	assertRemoved := func(source string) {
		t.Helper()
		b, err := bundle.Load(source)
		if err != nil {
			t.Errorf("load after the layer move: %v", err)
			return
		}
		if _, ok := b.Lookup(route, "POST", old, selectors); ok {
			t.Error("the moved layer still serves requests")
		}
		if c, ok := b.Lookup(route, "POST", current, selectors); !ok || c.Target() != "current" {
			t.Error("the remaining version lost its selector-scoped route")
		}
	}
	assertRemoved(dir)
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Errorf("Pack after the layer move: %v", err)
	} else {
		assertRemoved(archive)
	}
	stagedManifest := filepath.Join(stage, "resolution.yaml")
	if err := os.WriteFile(stagedManifest, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err == nil {
		t.Error("Load accepted a staged manifest that lost a surviving override")
	}
	if _, err := bundle.ReadFile(dir, "resolution.yaml"); err == nil {
		t.Error("ReadFile accepted a staged manifest that lost a surviving override")
	}
	if err := bundlegen.Pack(dir, filepath.Join(t.TempDir(), "modified.tar.gz")); err == nil {
		t.Error("Pack accepted a staged manifest that lost a surviving override")
	}
	if err := os.WriteFile(stagedManifest, []byte(revised), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, old); err != nil {
		t.Errorf("retry Remove after interruption: %v", err)
	} else {
		assertRemoved(dir)
		if _, err := os.Stat(stage); !os.IsNotExist(err) {
			t.Errorf("retry left the interrupted staging directory: %v", err)
		}
		if matches, err := filepath.Glob(filepath.Join(dir, bundle.StagingDirectoryPrefix+"*.remove.json")); err != nil || len(matches) != 0 {
			t.Errorf("retry left removal records: %v, %v", matches, err)
		}
	}
}

func TestLifecycleRetriesRemovalAfterManualRestore(t *testing.T) {
	dir := t.TempDir()
	const old, current, route = "1.0.0", "2.0.0", "/v3/echo"
	addLifecycleLayer(t, dir, old, route)
	addLifecycleLayer(t, dir, current, route)
	const original = `version: 1
overrides:
  - contract_version: 1.0.0
    route: {target: legacy}
  - contract_version: 2.0.0
    route: {target: current}
`
	revised, err := bundle.ResolutionWithoutVersion([]byte(original), old)
	if err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, dir, original)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"restored-removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, string(revised))
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), revised); err != nil {
		t.Fatal(err)
	}
	live, backup := filepath.Join(dir, old), filepath.Join(stage, "layer")
	if err := os.Rename(live, backup); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, dir, strings.Replace(original, "target: current", "target: saved", 1))
	if err := bundlegen.Remove(dir, old); err == nil || !strings.Contains(err.Error(), "resolution.yaml changed") {
		t.Fatalf("interrupted removal with an operator save: %v", err)
	}
	if err := os.Rename(backup, live); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, old); err != nil {
		t.Fatalf("retry Remove after restoring the layer: %v", err)
	}
	for _, name := range []string{stage, stage + ".remove.json"} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Errorf("retry left abandoned removal state at %s: %v", name, err)
		}
	}
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	sources := []string{dir}
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Errorf("Pack after retry: %v", err)
	} else {
		sources = append(sources, archive)
	}
	for _, source := range sources {
		b, err := bundle.Load(source)
		if err != nil {
			t.Errorf("Load after retry: %v", err)
			continue
		}
		if _, ok := b.Lookup(route, "POST", old); ok {
			t.Errorf("%s still serves the removed version", source)
		}
		if binding, ok := b.Lookup(route, "POST", current); !ok || binding.Target() != "saved" {
			t.Errorf("%s lost the operator's routing edit", source)
		}
	}
}

func TestLifecycleContinuesAfterInterruptedRemoval(t *testing.T) {
	dir := t.TempDir()
	const old, next, current, route = "1.0.0", "2.0.0", "3.0.0", "/v3/echo"
	for _, version := range []string{old, next, current} {
		addLifecycleLayer(t, dir, version, route)
	}
	const original = `version: 1
overrides:
  - contract_version: 1.0.0
    route: {target: legacy}
  - contract_version: 3.0.0
    route: {target: current}
`
	const revised = `version: 1
overrides:
  - contract_version: 3.0.0
    route: {target: current}
`
	bundletest.WriteResolution(t, dir, original)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, revised)
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), []byte(revised)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, old), filepath.Join(stage, "layer")); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, current); err == nil {
		t.Error("Remove accepted the current version")
	}
	verify := func(want ...string) {
		t.Helper()
		archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
		if err := bundlegen.Pack(dir, archive); err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{dir, archive} {
			b, err := bundle.Load(source)
			if err != nil {
				t.Fatal(err)
			}
			if got := b.Versions(); !slices.Equal(got, want) {
				t.Errorf("Versions = %v, want %v", got, want)
			}
			if c, ok := b.Lookup(route, "POST", current); !ok || c.Target() != "current" {
				t.Error("the surviving route was lost")
			}
		}
	}
	verify(next, current)
	if err := bundlegen.Remove(dir, next); err != nil {
		t.Fatalf("Remove next after interruption: %v", err)
	}
	verify(current)
}

func TestLifecycleRefusedRetirementKeepsPendingRemoval(t *testing.T) {
	dir := t.TempDir()
	const removed, retiring, next = "1.0.0", "2.0.0", "3.0.0"
	addLifecycleLayer(t, dir, removed, "/v3/echo")
	addLifecycleLayer(t, dir, retiring, "/v3/echo")
	addLifecycleLayer(t, dir, next, "/v3/different")
	const original = "version: 1\noverrides: [{contract_version: 1.0.0, route: {target: legacy}}]\n"
	bundletest.WriteResolution(t, dir, original)
	revised, err := bundle.ResolutionWithoutVersion([]byte(original), removed)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, string(revised))
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), removed, []byte(original), revised); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(stage, "layer")
	if err := os.Rename(filepath.Join(dir, removed), backup); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Retire(dir, retiring); err == nil {
		t.Fatal("retirement accepted incompatible routes")
	}
	if got := readLifecycleFile(t, filepath.Join(dir, "resolution.yaml")); string(got) != original {
		t.Error("refused retirement published the previous removal")
	}
	if _, err := os.Stat(backup); err != nil {
		t.Errorf("refused retirement lost the layer backup: %v", err)
	}
}

func TestLifecycleRefusedRemovalKeepsPendingRemoval(t *testing.T) {
	dir := t.TempDir()
	const old, next, current = "1.0.0", "2.0.0", "3.0.0"
	for _, version := range []string{old, next, current} {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	const original = "version: 1\noverrides:\n  - contract_version: 1.0.0\n    route: {target: legacy}\n  - contract_version: 3.0.0\n    transform: {target: 2.0.0}\n"
	revised, err := bundle.ResolutionWithoutVersion([]byte(original), old)
	if err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, dir, original)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, string(revised))
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), revised); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(stage, "layer")
	if err := os.Rename(filepath.Join(dir, old), backup); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, next); err == nil || !strings.Contains(err.Error(), "transform.target") {
		t.Errorf("Remove = %v, want an incoming override error", err)
	}
	if got := string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))); got != original {
		t.Error("refused removal published the pending manifest")
	}
	if _, err := os.Stat(backup); err != nil {
		t.Errorf("refused removal lost the pending backup: %v", err)
	}
}

func TestLifecycleClearsRemovalRecordWithoutStage(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"deleted")
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), "0.9.0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("Load: %v", err)
	}
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stage + ".remove.json"); !os.IsNotExist(err) {
		t.Errorf("the edit left a removal record without its stage: %v", err)
	}
}

func TestLifecycleFinishesPublishedRemoval(t *testing.T) {
	dir := t.TempDir()
	const old, current = "1.0.0", "2.0.0"
	addLifecycleLayer(t, dir, old, "/v3/echo")
	addLifecycleLayer(t, dir, current, "/v3/echo")
	const original = "version: 1\noverrides: [{contract_version: 1.0.0, route: {target: legacy}}]\n"
	revised, err := bundle.ResolutionWithoutVersion([]byte(original), old)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"published")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), revised); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, old), filepath.Join(stage, "layer")); err != nil {
		t.Fatal(err)
	}
	// The published manifest can receive further operator edits before cleanup.
	const saved = "version: 1\noverrides: [{contract_version: 2.0.0, route: {target: current}}]\n"
	bundletest.WriteResolution(t, dir, saved)
	if err := bundlegen.Remove(dir, old); err != nil {
		t.Fatalf("retry published removal: %v", err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Errorf("retry left the backup stage: %v", err)
	}
	if _, err := os.Stat(stage + ".remove.json"); !os.IsNotExist(err) {
		t.Errorf("retry left the removal record: %v", err)
	}
	if got := string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))); got != saved {
		t.Errorf("retry changed the published resolution: %q", got)
	}
}

func TestLifecycleLoadsInterruptedReplacement(t *testing.T) {
	dir := t.TempDir()
	const version, route = "1.0.0", "/v3/echo"
	addLifecycleLayer(t, dir, version, route)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"replacement")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageReplacement(openLifecycleTestRoot(t, dir), filepath.Base(stage), version); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, version), bundle.ReplacementBackupPath(stage)); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "replacement.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Errorf("pack interrupted replacement: %v", err)
	}
	for _, source := range []string{dir, archive} {
		b, err := bundle.Load(source)
		if err != nil {
			t.Errorf("load interrupted replacement: %v", err)
			continue
		}
		if _, ok := b.Lookup(route, "POST", version); !ok {
			t.Error("interrupted replacement lost the original route")
		}
	}
	if err := bundlegen.Add(lifecycleOpenAPI(t, "2.0.0", route), dir, false); err != nil {
		t.Fatalf("edit after interruption: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, version, "versions.yaml")); err != nil {
		t.Errorf("edit did not restore the interrupted layer: %v", err)
	}
}

func TestLifecycleIgnoresUnrecordedRemoval(t *testing.T) {
	dir := t.TempDir()
	const current, route = "2.0.0", "/v3/echo"
	addLifecycleLayer(t, dir, current, route)
	const original = `version: 1
overrides:
  - contract_version: 2.0.0
    tenant: partner
    route: {target: current}
`
	bundletest.WriteResolution(t, dir, original)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"leftover")
	if err := os.MkdirAll(filepath.Join(stage, "layer"), 0o755); err != nil {
		t.Fatal(err)
	}
	const staged = "version: 1\n"
	record := fmt.Sprintf(`{"version":"1.0.0","resolution_sha256":"%x","original_sha256":"%x","replacement_sha256":"%x"}`,
		sha256.Sum256([]byte(original)), sha256.Sum256([]byte(original)), sha256.Sum256([]byte(staged)))
	if err := os.WriteFile(filepath.Join(stage, "remove.json"), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, staged)
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Fatalf("Pack with an unrecorded removal: %v", err)
	}
	for _, source := range []string{dir, archive} {
		b, err := bundle.Load(source)
		if err != nil {
			t.Errorf("Load %s: %v", source, err)
			continue
		}
		c, ok := b.Lookup(route, "POST", current, bundle.Selectors{Tenant: "partner"})
		if !ok || c.Target() != "current" {
			t.Errorf("Load %s lost the current version's selector-scoped route", source)
		}
	}
}

func TestLifecycleRejectsRecordedRemovalChangingSurvivingOverrides(t *testing.T) {
	const old, current, route = "1.0.0", "2.0.0", "/v3/echo"
	const surviving = `  - contract_version: 2.0.0
    tenant: partner
    route: {target: current}
`
	const header = "version: 1\noverrides:\n"
	const original = header + "  - contract_version: 1.0.0\n    route: {target: legacy}\n" + surviving
	for _, tc := range []struct{ name, replacement string }{
		{"missing override", "version: 1\noverrides: []\n"},
		{"changed selector", header + strings.Replace(surviving, "tenant: partner", "tenant: affiliate", 1)},
		{"changed target", header + strings.Replace(surviving, "target: current", "target: future", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			addLifecycleLayer(t, dir, old, route)
			addLifecycleLayer(t, dir, current, route)
			bundletest.WriteResolution(t, dir, original)
			stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
			if err := os.Mkdir(stage, 0o755); err != nil {
				t.Fatal(err)
			}
			bundletest.WriteResolution(t, stage, tc.replacement)
			if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), []byte(tc.replacement)); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(dir, old), filepath.Join(stage, "layer")); err != nil {
				t.Fatal(err)
			}
			if _, err := bundle.Load(dir); err == nil {
				t.Error("Load accepted a change to surviving overrides")
			}
			if _, err := bundle.ReadFile(dir, "resolution.yaml"); err == nil {
				t.Error("ReadFile accepted a change to surviving overrides")
			}
			if err := bundlegen.Pack(dir, filepath.Join(t.TempDir(), "bundle.tar.gz")); err == nil {
				t.Error("Pack accepted a change to surviving overrides")
			}
		})
	}
}

func TestLifecycleRemoveRefusesIncomingTransform(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	const original = `version: 1
overrides:
  - contract_version: "2.0.0"
    tenant: partner
    transform: {target: "1.0.0"}
`
	bundletest.WriteResolution(t, dir, original)
	path := filepath.Join(dir, "1.0.0", "versions.yaml")
	before := readLifecycleFile(t, path)
	err := bundlegen.Remove(dir, "1.0.0")
	if err == nil || !strings.Contains(err.Error(), "2.0.0") || !strings.Contains(err.Error(), "transform.target") {
		t.Errorf("Remove must report the incoming override, got %v", err)
	}
	if string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))) != original ||
		!bytes.Equal(readLifecycleFile(t, path), before) {
		t.Error("Remove changed the bundle after refusing it")
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleRejectsUnloadableEdit(t *testing.T) {
	t.Run("Retire", func(t *testing.T) {
		dir := t.TempDir()
		addLifecycleLayer(t, dir, "1.0.0", "/older")
		addLifecycleLayer(t, dir, "2.0.0", "/newer")
		const original = "version: 1 # original\noverrides: []\n"
		bundletest.WriteResolution(t, dir, original)
		if err := bundlegen.Retire(dir, "1.0.0"); err == nil {
			t.Error("Retire accepted a bundle with incompatible routes")
		}
		if string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))) != original {
			t.Error("Retire changed resolution.yaml after validation failed")
		}
	})
	t.Run("Remove", func(t *testing.T) {
		dir := t.TempDir()
		addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
		addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
		const original = "version: 1\noverrides:\n  - contract_version: 2.0.0\n    route: {target: backend, future_key: value}\n"
		bundletest.WriteResolution(t, dir, original)
		if err := bundlegen.Remove(dir, "1.0.0"); err == nil {
			t.Error("Remove accepted a bundle that fails schema validation")
		}
		if _, err := os.Stat(filepath.Join(dir, "1.0.0")); err != nil {
			t.Errorf("Remove changed the layer after validation failed: %v", err)
		}
		if string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))) != original {
			t.Error("Remove changed resolution.yaml after validation failed")
		}
	})
}

func TestLifecycleVersionOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"semantic", []string{"1.9.0", "1.10.0-rc.2", "1.10.0-rc.10", "1.10.0"}},
		{"semantic build metadata", []string{"0.9.0", "1.0.0+build10", "1.0.0+build2"}},
		{"mixed date and semantic", []string{"2024-11", "2025.1.0"}},
		{"mixed natural suffix", []string{"1.2.3-file_1", "1.2.3-z"}},
		{"mixed natural prefix", []string{"2.0", "v1.0.0"}},
		{"mixed interleaved", []string{"1.0.0", "build9", "v2.0.0"}},
		{"natural", []string{"build9", "build10", "build11"}},
		{"date", []string{"2024-11", "2025-01", "2026-06"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, v := range slices.Backward(tc.want) {
				addLifecycleLayer(t, dir, v, "/v3/echo")
			}
			oldest, next, newest := tc.want[0], tc.want[1], tc.want[len(tc.want)-1]
			b, err := bundle.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := b.Versions(); !slices.Equal(got, tc.want) {
				t.Errorf("Versions = %v, want %v", got, tc.want)
			}
			if err := bundlegen.Remove(dir, next); err == nil {
				t.Fatal("Remove accepted a layer newer than the oldest")
			}
			if err := bundlegen.Retire(dir, oldest); err != nil {
				t.Errorf("Retire oldest: %v", err)
			} else if got := resolutionTransformFor(t, dir, oldest).Target; got != next {
				t.Errorf("Retire targets %q, want %q", got, next)
			}
			if err := bundlegen.Remove(dir, newest); err == nil {
				t.Error("Remove accepted the newest version")
			}
			if err := bundlegen.Remove(dir, oldest); err != nil {
				t.Errorf("Remove oldest: %v", err)
			}
			b, err = bundle.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := b.Versions(); !slices.Equal(got, tc.want[1:]) {
				t.Errorf("Versions after Remove = %v, want %v", got, tc.want[1:])
			}
		})
	}
}

func TestLifecycleRetireRefusesCyclicVersionOrder(t *testing.T) {
	for _, versions := range [][]string{
		{"2024-11", "v1.0.0", "2.0.0", "v2025.1.0"},
		{"1.02.3", "1.2.3-file_1", "1.2.3-z", "1.2.3", "1.2.4"},
	} {
		t.Run(versions[0], func(t *testing.T) {
			dir := t.TempDir()
			for _, version := range versions {
				addLifecycleLayer(t, dir, version, "/v3/echo")
			}
			b, err := bundle.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := b.Versions(); !slices.Equal(got, versions) {
				t.Errorf("Versions = %v, want %v", got, versions)
			}
			if err := bundlegen.Retire(dir, versions[0]); err == nil || !strings.Contains(err.Error(), "no consistent version order") {
				t.Errorf("Retire error = %v, want inconsistent order error", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "resolution.yaml")); !os.IsNotExist(err) {
				t.Errorf("Retire changed resolution.yaml: %v", err)
			}
			for _, version := range versions {
				if _, err := os.Stat(filepath.Join(dir, version)); err != nil {
					t.Errorf("Retire changed layer %q: %v", version, err)
				}
			}
		})
	}
}

func TestLifecycleRetiresBeforeCyclicNewerVersions(t *testing.T) {
	dir := t.TempDir()
	const old, next = "1.9.0", "1.10.0"
	for _, version := range []string{old, next, "v2.0.0", "3.0.0", "2024-11"} {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	if err := bundlegen.Retire(dir, old); err != nil {
		t.Fatal(err)
	}
	if got := resolutionTransformFor(t, dir, old).Target; got != next {
		t.Errorf("Retire targets %q, want %q", got, next)
	}
}

func TestLifecycleRespectsEqualPrecedence(t *testing.T) {
	for _, tc := range []struct{ name, first, second, newer string }{
		{"semantic", "1.0.0+build1", "1.0.0+build2", "1.1.0"},
		{"natural", "2024-09", "2024-9", "2024-10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testLifecycleEqualPrecedence(t, tc.first, tc.second, tc.newer)
		})
	}
}

func testLifecycleEqualPrecedence(t *testing.T, first, second, newer string) {
	t.Helper()
	dir := t.TempDir()
	for _, version := range []string{second, first} {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Versions(); !slices.Equal(got, []string{first, second}) {
		t.Errorf("Versions = %v, want deterministic ordering by name", got)
	}
	if err := bundlegen.Retire(dir, first); err == nil {
		t.Error("Retire accepted a target with equal precedence")
	}
	if err := bundlegen.Remove(dir, first); err == nil {
		t.Fatal("Remove accepted a layer with equal precedence")
	}
	addLifecycleLayer(t, dir, newer, "/v3/echo")
	if err := bundlegen.Retire(dir, first); err != nil {
		t.Fatal(err)
	}
	if got := resolutionTransformFor(t, dir, first).Target; got != newer {
		t.Errorf("Retire targets %q, want %q", got, newer)
	}
}

func TestLifecycleRemovesOldestBeforeCyclicNewerVersions(t *testing.T) {
	dir := t.TempDir()
	const oldest = "1.0.0"
	for _, version := range []string{oldest, "2024-11", "v2.0.0", "3.0.0", "v2025.1.0"} {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	if err := bundlegen.Remove(dir, "3.0.0"); err == nil {
		t.Fatal("Remove accepted a newer layer")
	}
	if err := bundlegen.Remove(dir, oldest); err != nil {
		t.Fatalf("Remove rejected the oldest layer: %v", err)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if versions := b.Versions(); len(versions) != 4 || slices.Contains(versions, oldest) {
		t.Errorf("Versions after Remove = %v, want the four newer layers", versions)
	}
}

const lifecycleTempPrefix = ".wavefront-tmp-"

func TestLifecycleIgnoresTemporaryEntries(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	archiveDir := t.TempDir()
	before := filepath.Join(archiveDir, "before.tar.gz")
	if err := bundlegen.Pack(dir, before); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(dir, lifecycleTempPrefix+"partial-layer")
	if err := os.Mkdir(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, leftover, "incomplete")
	if err := os.WriteFile(filepath.Join(dir, lifecycleTempPrefix+"partial-resolution"), []byte("incomplete"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("Load must ignore leftover temporary entries: %v", err)
	}
	after := filepath.Join(archiveDir, "after.tar.gz")
	if err := bundlegen.Pack(dir, after); err != nil {
		t.Errorf("Pack must ignore leftover temporary entries: %v", err)
	} else if !bytes.Equal(readLifecycleFile(t, before), readLifecycleFile(t, after)) {
		t.Error("temporary entries changed the packed archive")
	}
	if err := bundlegen.Retire(dir, "1.0.0"); err != nil {
		t.Errorf("Retire with leftovers: %v", err)
	}
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Errorf("Remove with leftovers: %v", err)
	}
	if err := bundlegen.Add(lifecycleOpenAPI(t, lifecycleTempPrefix+"reserved", "/v3/echo"), dir, false); err == nil {
		t.Error("Add accepted a reserved version")
	}
}

func TestLifecycleIgnoresReservedLayers(t *testing.T) {
	for _, version := range []string{lifecycleTempPrefix + "leftover", bundle.StagingDirectoryPrefix + "leftover", ".WAVEFRONT-TMP-leftover"} {
		t.Run(version, func(t *testing.T) {
			dir := t.TempDir()
			const route = "/v3/echo"
			addLifecycleLayer(t, dir, "1.0.0", route)
			addLifecycleLayer(t, dir, "2.0.0", route)
			archiveDir := t.TempDir()
			before := filepath.Join(archiveDir, "before.tar.gz")
			if err := bundlegen.Pack(dir, before); err != nil {
				t.Fatal(err)
			}

			addLifecycleLayer(t, dir, "draft", route)
			manifest := filepath.Join(dir, "draft", "versions.yaml")
			raw := bytes.ReplaceAll(readLifecycleFile(t, manifest), []byte("draft"), []byte(version))
			if err := os.WriteFile(manifest, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			reserved := filepath.Join(dir, version)
			if err := os.Rename(filepath.Join(dir, "draft"), reserved); err != nil {
				t.Fatal(err)
			}

			for _, force := range []bool{false, true} {
				source := lifecycleOpenAPI(t, version, "/v3/replacement")
				if err := bundlegen.Add(source, dir, force); err == nil || !strings.Contains(err.Error(), "reserved prefix") {
					t.Errorf("Add (force = %t) error = %v, want reserved prefix error", force, err)
				}
			}
			missing := filepath.Join(t.TempDir(), "missing")
			if err := bundlegen.Add(lifecycleOpenAPI(t, version, route), missing, true); err == nil {
				t.Error("Add accepted a reserved version in a missing bundle")
			}
			if _, err := os.Lstat(missing); !os.IsNotExist(err) {
				t.Errorf("rejected Add created the bundle directory: %v", err)
			}

			b, err := bundle.Load(dir)
			if err != nil {
				t.Error(err)
			} else if got := b.Versions(); !slices.Equal(got, []string{"1.0.0", "2.0.0"}) {
				t.Errorf("Versions = %v, want the two ordinary versions", got)
			}
			after := filepath.Join(archiveDir, "after.tar.gz")
			if err := bundlegen.Pack(dir, after); err != nil {
				t.Error(err)
			} else if !bytes.Equal(readLifecycleFile(t, before), readLifecycleFile(t, after)) {
				t.Error("reserved entry changed the packed archive")
			}

			if err := bundlegen.Retire(dir, "1.0.0"); err != nil {
				t.Errorf("retire with reserved entry: %v", err)
			}
			if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
				t.Errorf("remove with reserved entry: %v", err)
			}
		})
	}
}

func TestLifecycleIgnoresInterruptedReservedReplacement(t *testing.T) {
	dir := t.TempDir()
	const version = lifecycleTempPrefix + "edit-lock"
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"replacement")
	backup := filepath.Join(stage, bundle.PreviousLayerDirectory)
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage+".replace", []byte(version), 0o644); err != nil {
		t.Fatal(err)
	}
	if pending, err := bundle.PendingDirectoryReplacement(openLifecycleTestRoot(t, dir)); err != nil || pending != nil {
		t.Errorf("reserved replacement returned %+v, %v", pending, err)
	}
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
}

func TestLifecycleSkipsReservedReplacementBeforeInspectingBackup(t *testing.T) {
	dir := t.TempDir()
	const route = "/v3/echo"
	addLifecycleLayer(t, dir, "1.0.0", route)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"replacement")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageReplacement(openLifecycleTestRoot(t, dir), filepath.Base(stage), lifecycleTempPrefix+"old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, bundle.PreviousLayerDirectory), []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("Load with reserved record: %v", err)
	}
	if err := bundlegen.Pack(dir, filepath.Join(t.TempDir(), "bundle.tar.gz")); err != nil {
		t.Errorf("Pack with reserved record: %v", err)
	}
	if err := bundlegen.Add(lifecycleOpenAPI(t, "2.0.0", route), dir, false); err != nil {
		t.Errorf("Add with reserved record: %v", err)
	}
}

func TestLifecycleRemoveRejectsEmptyVersion(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	if err := bundlegen.Remove(dir, ""); err == nil {
		t.Error("Remove accepted an empty version")
	}
}

func TestLifecycleRouteYAML(t *testing.T) {
	for _, route := range []string{"/catalog/items: special # detail", "/catalog/\u2028items"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			addLifecycleLayer(t, dir, "1.0.0", route)
			b, err := bundle.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if c, ok := b.Lookup(route, "POST", "1.0.0"); !ok || c.Route() != route {
				t.Errorf("bundle did not bind %q", route)
			}
		})
	}
	for _, path := range []string{"catalog/items", " /catalog/items", "/catalog/items ", "/catalog/items\u00a0", "/catalog\nitems", "/catalog\u0085items"} {
		t.Run(path, func(t *testing.T) {
			if err := bundlegen.Add(lifecycleOpenAPI(t, "1.0.0", path), t.TempDir(), false); err == nil {
				t.Error("Add accepted an invalid path key")
			}
		})
	}
}

func TestLifecycleRouteUsesVersionOneManifest(t *testing.T) {
	dir := t.TempDir()
	const route = "/catalog/items: special # detail"
	addLifecycleLayer(t, dir, "1.0.0", route)
	var manifest struct {
		Version   int `yaml:"version"`
		Contracts []struct {
			Version       string            `yaml:"contract_version"`
			Route         string            `yaml:"route"`
			Method        string            `yaml:"method"`
			Request       string            `yaml:"request_message"`
			Response      string            `yaml:"response_message"`
			ErrorMessages map[string]string `yaml:"error_messages"`
			Strict        bool              `yaml:"strict"`
		} `yaml:"contracts"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(readLifecycleFile(t, filepath.Join(dir, "1.0.0", "versions.yaml"))))
	decoder.KnownFields(true)
	if err := decoder.Decode(&manifest); err != nil {
		t.Fatalf("decode version 1 manifest: %v", err)
	}
	if manifest.Version != 1 || len(manifest.Contracts) != 1 || manifest.Contracts[0].Route != route {
		t.Errorf("manifest = %+v, want one binding for %q", manifest, route)
	}
}

func TestLifecycleLoadsLegacyRouteWithSurroundingSpace(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/catalog/items")
	manifest := filepath.Join(dir, "1.0.0", "versions.yaml")
	raw := readLifecycleFile(t, manifest)
	raw = bytes.Replace(raw, []byte("route: /catalog/items"), []byte(`route: " /catalog/items "`), 1)
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Lookup("/catalog/items", "POST", "1.0.0"); !ok {
		t.Error("bundle did not bind the legacy route after trimming surrounding space")
	}
}

func TestLifecycleRemovePreservesSharedAnchors(t *testing.T) {
	dir := t.TempDir()
	for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	bundletest.WriteResolution(t, dir, `version: 1
overrides:
  - contract_version: "1.0.0"
    route: &shared {target: partner-backend} # partner backend rationale
  - contract_version: "2.0.0"
    tenant: partner
    route: *shared # shared route
  - contract_version: "3.0.0"
    route: *shared
`)
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"2.0.0", "3.0.0"} {
		c, ok := b.Lookup("/v3/echo", "POST", version, bundle.Selectors{Tenant: "partner"})
		if !ok || c.Target() != "partner-backend" {
			t.Errorf("version %s lost the shared route", version)
		}
	}
	if c, ok := b.Lookup("/v3/echo", "POST", "2.0.0"); !ok || c.Target() != "" {
		t.Error("the shared route escaped its tenant selector")
	}
	raw := readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))
	for _, want := range []string{"&shared", "*shared", "# shared route", "# partner backend rationale"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("resolution lost %q", want)
		}
	}
}

func stageLegacyAnchorRemoval(t *testing.T) (dir, stage string) {
	t.Helper()
	dir = t.TempDir()
	const old, current, route = "1.0.0", "2.0.0", "/v3/echo"
	addLifecycleLayer(t, dir, old, route)
	addLifecycleLayer(t, dir, current, route)
	const original = `version: 1
overrides:
  - contract_version: "1.0.0"
    route: &shared {target: partner-backend} # partner backend rationale
  - contract_version: "2.0.0"
    tenant: partner
    route: *shared # shared route
`
	// Earlier editors kept only the alias's inline comment on the moved anchor.
	const legacy = `version: 1
overrides:
  - contract_version: "2.0.0"
    tenant: partner
    route: &shared {target: partner-backend} # shared route
`
	bundletest.WriteResolution(t, dir, original)
	stage = filepath.Join(dir, bundle.StagingDirectoryPrefix+"legacy-removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, legacy)
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), []byte(legacy)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, old), filepath.Join(stage, "layer")); err != nil {
		t.Fatal(err)
	}
	return dir, stage
}

func TestLifecycleRecoversLegacyRemovalWithSharedAnchors(t *testing.T) {
	const old, current, route = "1.0.0", "2.0.0", "/v3/echo"
	dir, _ := stageLegacyAnchorRemoval(t)
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Errorf("pack interrupted removal: %v", err)
	}
	for _, source := range []string{dir, archive} {
		b, err := bundle.Load(source)
		if err != nil {
			t.Errorf("load interrupted removal: %v", err)
			continue
		}
		if c, ok := b.Lookup(route, "POST", current, bundle.Selectors{Tenant: "partner"}); !ok || c.Target() != "partner-backend" {
			t.Error("interrupted removal lost the shared route")
		}
		if c, ok := b.Lookup(route, "POST", current); !ok || c.Target() != "" {
			t.Error("the shared route escaped its tenant selector")
		}
	}
	if err := bundlegen.Remove(dir, old); err != nil {
		t.Fatalf("recover interrupted removal: %v", err)
	}
	got := string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml")))
	for _, comment := range []string{"# partner backend rationale", "# shared route"} {
		if !strings.Contains(got, comment) {
			t.Errorf("recovered manifest lost %q", comment)
		}
	}
}

func TestLifecycleRestartsAfterRecoveryManifestRename(t *testing.T) {
	dir, stage := stageLegacyAnchorRemoval(t)
	root := openLifecycleTestRoot(t, dir)
	pending, _, err := bundle.DirectoryRemovalRecovery(root)
	if err != nil || pending == nil || pending.Published {
		t.Fatalf("expected a removal awaiting publication, got %+v, %v", pending, err)
	}
	corrected := pending.Resolution
	if bytes.Equal(corrected, readLifecycleFile(t, filepath.Join(stage, "resolution.yaml"))) {
		t.Fatal("recovery must publish a different revision from the staged manifest")
	}
	if err := pending.RecordRecoveryResolution(root); err != nil {
		t.Fatal(err)
	}
	// Stop after the corrected manifest's rename, before RecordPublication.
	tmp := filepath.Join(dir, bundle.TemporaryEntryPrefix+"recovered.yaml")
	if err := os.WriteFile(tmp, corrected, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "resolution.yaml")); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{dir, archive} {
		if _, err := bundle.Load(source); err != nil {
			t.Fatal(err)
		}
		if got, err := bundle.ReadFile(source, "resolution.yaml"); err != nil || !bytes.Equal(got, corrected) {
			t.Fatalf("read recovered manifest: got %q, %v, want %q", got, err, corrected)
		}
	}
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stage after restart: %v, want cleanup", err)
	}
}

func TestLifecycleConcurrentRetire(t *testing.T) {
	dir := t.TempDir()
	versions := []string{"1.0.0", "2.0.0", "3.0.0", "4.0.0", "5.0.0", "6.0.0"}
	for _, version := range versions {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	type result struct {
		version string
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, len(versions)-1)
	for _, version := range versions[:len(versions)-1] {
		go func() {
			<-start
			results <- result{version, bundlegen.Retire(dir, version)}
		}()
	}
	close(start)
	var contended []string
	for range len(versions) - 1 {
		r := <-results
		if errors.Is(r.err, os.ErrExist) {
			contended = append(contended, r.version)
		} else if r.err != nil {
			t.Error(r.err)
		}
	}
	for _, version := range contended {
		if err := bundlegen.Retire(dir, version); err != nil {
			t.Errorf("retry contended retirement of %s: %v", version, err)
		}
	}
	for i, version := range versions[:len(versions)-1] {
		if got := resolutionTransformFor(t, dir, version).Target; got != versions[i+1] {
			t.Errorf("retirement of %s targets %s, want %s", version, got, versions[i+1])
		}
	}
}

func openLifecycleTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}
