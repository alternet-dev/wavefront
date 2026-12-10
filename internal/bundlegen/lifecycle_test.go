package bundlegen_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
		{"mixed date and semantic", []string{"2024-11", "2025.1.0"}},
		{"mixed natural suffix", []string{"1.2.3-file_1", "1.2.3-z"}},
		{"mixed natural prefix", []string{"2.0", "v1.0.0"}},
		{"mixed interleaved", []string{"1.0.0", "build9", "v2.0.0"}},
		{"mixed prefix cycle", []string{"2024-11", "v1.0.0", "2.0.0", "v2025.1.0"}},
		{"mixed prerelease cycle", []string{"1.02.3", "1.2.3-file_1", "1.2.3-z", "1.2.3", "1.2.4"}},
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

func TestLifecyclePreservesLegacyPrefixedLayer(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "legacy", "/v3/echo")
	legacy := lifecycleTempPrefix + "legacy"
	manifest := filepath.Join(dir, "legacy", "versions.yaml")
	raw := readLifecycleFile(t, manifest)
	raw = bytes.Replace(raw, []byte(`contract_version: "legacy"`), []byte(`contract_version: "`+legacy+`"`), 1)
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "legacy"), filepath.Join(dir, legacy)); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Errorf("Pack: %v", err)
	}
	for _, source := range []string{dir, archive} {
		b, err := bundle.Load(source)
		if err != nil {
			t.Errorf("Load %s: %v", source, err)
			continue
		}
		if _, ok := b.Lookup("/v3/echo", "POST", legacy); !ok {
			t.Errorf("Load %s lost the binding for %q", source, legacy)
		}
	}
	if err := bundlegen.Retire(dir, legacy); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if got := resolutionTransformFor(t, dir, legacy).Target; got != "1.0.0" {
		t.Errorf("Retire targets %q, want 1.0.0", got)
	}
	if err := bundlegen.Remove(dir, legacy); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

func TestLifecycleRouteYAML(t *testing.T) {
	for _, route := range []string{"/catalog/items: special # detail", "/catalog/items ", "/catalog/\u2028items"} {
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
	for _, path := range []string{"catalog/items", " /catalog/items", "/catalog\nitems", "/catalog\u0085items"} {
		t.Run(path, func(t *testing.T) {
			if err := bundlegen.Add(lifecycleOpenAPI(t, "1.0.0", path), t.TempDir(), false); err == nil {
				t.Error("Add accepted an invalid path key")
			}
		})
	}
}

func TestLifecycleLoadsLegacyRouteWithLeadingSpace(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/catalog/items")
	manifest := filepath.Join(dir, "1.0.0", "versions.yaml")
	raw := readLifecycleFile(t, manifest)
	raw = bytes.Replace(raw, []byte("route: /catalog/items"), []byte(`route: " /catalog/items"`), 1)
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Lookup("/catalog/items", "POST", "1.0.0"); !ok {
		t.Error("bundle did not bind the legacy route after trimming leading space")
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
    route: &shared {target: partner-backend}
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
	for _, want := range []string{"&shared", "*shared", "# shared route"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("resolution lost %q", want)
		}
	}
}

func TestLifecycleConcurrentRetire(t *testing.T) {
	dir := t.TempDir()
	versions := []string{"1.0.0", "2.0.0", "3.0.0", "4.0.0", "5.0.0", "6.0.0"}
	for _, version := range versions {
		addLifecycleLayer(t, dir, version, "/v3/echo")
	}
	start := make(chan struct{})
	results := make(chan error, len(versions)-1)
	for _, version := range versions[:len(versions)-1] {
		go func() {
			<-start
			results <- bundlegen.Retire(dir, version)
		}()
	}
	close(start)
	for range len(versions) - 1 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	for i, version := range versions[:len(versions)-1] {
		if got := resolutionTransformFor(t, dir, version).Target; got != versions[i+1] {
			t.Errorf("retirement of %s targets %s, want %s", version, got, versions[i+1])
		}
	}
}
