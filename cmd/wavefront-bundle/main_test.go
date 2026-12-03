package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSampleOpenAPI(t *testing.T) string {
	t.Helper()
	const doc = `{"openapi":"3.0.0","info":{"title":"t","version":"2026-05-17"},
"paths":{"/v3/echo":{"post":{
"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}},
"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}}}}}},
"components":{"schemas":{"Req":{"type":"object","properties":{"text":{"type":"string"}}}}}}`
	p := filepath.Join(t.TempDir(), "openapi.json")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatalf("write openapi: %v", err)
	}
	return p
}

func TestRunAddCreatesALayer(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard)
	if code != 0 {
		t.Fatalf("run add: exit code %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2026-05-17", "versions.yaml")); err != nil {
		t.Fatalf("layer not created: %v", err)
	}
}

func TestRunPackCreatesAVerifiableArchive(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("run add: exit code %d, want 0", code)
	}
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if code := run([]string{"pack", "--bundle", bundleDir, "--out", archive}, io.Discard); code != 0 {
		t.Fatalf("run pack: exit code %d, want 0", code)
	}
	if code := run([]string{"verify", "--bundle", archive}, io.Discard); code != 0 {
		t.Fatalf("verify packed archive: exit code %d, want 0", code)
	}
}

func TestRunPackRequiresBundleAndOutput(t *testing.T) {
	if code := run([]string{"pack", "--bundle", t.TempDir()}, io.Discard); code != 2 {
		t.Fatalf("pack without --out: exit code %d, want 2", code)
	}
	if code := run([]string{"pack", "--out", filepath.Join(t.TempDir(), "bundle.tar.gz")}, io.Discard); code != 2 {
		t.Fatalf("pack without --bundle: exit code %d, want 2", code)
	}
}

// TestRunAddRefusesReAddWithoutForce confirms the default behaviour: a
// second add against the same info.version is a hard error.
func TestRunAddRefusesReAddWithoutForce(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("first add: exit %d, want 0", code)
	}
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code == 0 {
		t.Fatal("second add without --force: want non-zero exit code")
	}
}

// writeSampleOpenAPIExtraRoute writes a same-info.version OpenAPI with an
// extra route so a re-add with --force visibly changes the layer contents.
func writeSampleOpenAPIExtraRoute(t *testing.T) string {
	t.Helper()
	const doc = `{"openapi":"3.0.0","info":{"title":"t","version":"2026-05-17"},
"paths":{
"/v3/echo":{"post":{
"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}},
"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}}}}},
"/v3/ping":{"post":{
"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}},
"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}}}}}
},
"components":{"schemas":{"Req":{"type":"object","properties":{"text":{"type":"string"}}}}}}`
	p := filepath.Join(t.TempDir(), "openapi-extra.json")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatalf("write openapi: %v", err)
	}
	return p
}

// TestRunAddForceOverwritesExistingLayer drives the CLI: emit a layer,
// re-run with --force against a same-info.version OpenAPI that carries a
// new route, and verify the layer dir now reflects the new content.
func TestRunAddForceOverwritesExistingLayer(t *testing.T) {
	in1 := writeSampleOpenAPI(t)
	in2 := writeSampleOpenAPIExtraRoute(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in1, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("first add: exit %d, want 0", code)
	}
	versionsPath := filepath.Join(bundleDir, "2026-05-17", "versions.yaml")
	pre, err := os.ReadFile(versionsPath)
	if err != nil {
		t.Fatalf("read versions.yaml after first add: %v", err)
	}
	if strings.Contains(string(pre), "/v3/ping") {
		t.Fatalf("pre-condition violated: first add already contains /v3/ping:\n%s", pre)
	}

	if code := run([]string{"add", "--force", "--openapi", in2, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add --force: exit %d, want 0", code)
	}
	post, err := os.ReadFile(versionsPath)
	if err != nil {
		t.Fatalf("read versions.yaml after force re-add: %v", err)
	}
	if !strings.Contains(string(post), "/v3/ping") {
		t.Errorf("force re-add did not replace the layer; /v3/ping missing from versions.yaml:\n%s", post)
	}
	if !strings.Contains(string(post), "/v3/echo") {
		t.Errorf("force re-add lost the original route /v3/echo:\n%s", post)
	}
}

// TestRunAddForceOnFreshBundle confirms --force is a no-op when there is
// no existing layer to overwrite: the add succeeds like a regular one.
func TestRunAddForceOnFreshBundle(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	code := run([]string{"add", "--force", "--openapi", in, "--bundle", bundleDir}, io.Discard)
	if code != 0 {
		t.Fatalf("add --force on a fresh bundle: exit %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2026-05-17", "versions.yaml")); err != nil {
		t.Fatalf("force-add on a fresh bundle did not produce a layer: %v", err)
	}
}

func TestRunUnknownSubcommand(t *testing.T) {
	var errOut bytes.Buffer
	code := run([]string{"frobnicate"}, &errOut)
	if code == 0 {
		t.Fatal("unknown subcommand: want non-zero exit code")
	}
	if !strings.Contains(errOut.String(), `"frobnicate"`) {
		t.Errorf("unknown subcommand error should quote the name, got:\n%s", errOut.String())
	}
}

func TestRunNoSubcommand(t *testing.T) {
	var errOut bytes.Buffer
	code := run(nil, &errOut)
	if code == 0 {
		t.Fatal("no subcommand: want non-zero exit code")
	}
	for _, want := range []string{"add", "pack", "remove", "retire", "verify", "draft-shim", "gen-types"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("no-subcommand usage should list %q, got:\n%s", want, errOut.String())
		}
	}
}

// TestRunGenTypesHelpListsFlags verifies that --help advertises the surface
// of the gen-types subcommand so users can discover the generator inputs,
// the external plugin-path escape hatch, and the repeatable --opt flag.
func TestRunGenTypesHelpListsFlags(t *testing.T) {
	var errOut bytes.Buffer
	if code := runGenTypes([]string{"--help"}, &errOut, io.Discard); code != 0 {
		t.Fatalf("gen-types --help: exit %d, want 0", code)
	}
	for _, want := range []string{"-bundle", "-out", "-plugin", "-plugin-path", "-opt", "-version"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("gen-types --help output missing %q:\n%s", want, errOut.String())
		}
	}
}

// TestRunGenTypesErrorPrefix pins the stderr prefix on the GenTypes error
// path so the CLI's diagnostics remain greppable from shell pipelines.
func TestRunGenTypesErrorPrefix(t *testing.T) {
	missingBundle := filepath.Join(t.TempDir(), "missing")
	var errOut bytes.Buffer
	code := runGenTypes([]string{
		"--bundle", missingBundle,
		"--out", filepath.Join(t.TempDir(), "generated"),
		"--plugin", "go",
	}, &errOut, io.Discard)
	if code != 1 {
		t.Fatalf("gen-types with missing bundle: exit %d, want 1", code)
	}
	if !strings.HasPrefix(errOut.String(), "wavefront-bundle:") {
		t.Errorf("gen-types error should start with the command prefix, got:\n%s", errOut.String())
	}
}

func TestRunGenTypesRequiresFlags(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--bundle", "bundle", "--out", "out"},
		{"--bundle", "bundle", "--plugin", "go"},
		{"--out", "out", "--plugin", "go"},
	} {
		var errOut bytes.Buffer
		if code := runGenTypes(args, &errOut, io.Discard); code != 2 {
			t.Errorf("runGenTypes(%v) exit = %d, want 2", args, code)
		}
		if !strings.Contains(errOut.String(), "usage: wavefront-bundle gen-types") {
			t.Errorf("runGenTypes(%v) stderr missing usage:\n%s", args, errOut.String())
		}
	}
}

func TestRunGenTypesHelp(t *testing.T) {
	if code := runGenTypes([]string{"--help"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("gen-types --help exit = %d, want 0", code)
	}
}

func TestRunDispatchesGenTypes(t *testing.T) {
	missingBundle := filepath.Join(t.TempDir(), "missing")
	code := run([]string{
		"gen-types",
		"--bundle", missingBundle,
		"--out", filepath.Join(t.TempDir(), "generated"),
		"--plugin", "go",
	}, io.Discard)
	if code != 1 {
		t.Fatalf("run gen-types with missing bundle exit = %d, want 1", code)
	}
}

func TestRunGenTypesRejectsUnexpectedArgument(t *testing.T) {
	var errOut bytes.Buffer
	code := run([]string{
		"gen-types", "--bundle", t.TempDir(), "--out", t.TempDir(), "--plugin", "go",
		"extra.proto", "--version", "2024-11",
	}, &errOut)
	if code != 2 {
		t.Fatalf("gen-types with an unexpected argument: exit %d, want 2; stderr: %s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "extra.proto") {
		t.Errorf("diagnostic should identify the unexpected argument: %s", errOut.String())
	}
}

func TestRepeatedFlagPreservesGeneratorOptions(t *testing.T) {
	var options repeatedFlag
	if err := options.Set("paths=source_relative"); err != nil {
		t.Fatalf("Set first option: %v", err)
	}
	if err := options.Set("M{source}=example.com/client/gen"); err != nil {
		t.Fatalf("Set second option: %v", err)
	}
	want := "paths=source_relative,M{source}=example.com/client/gen"
	if got := options.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}

func TestRunRemoveDeletesTheOldestLayer(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	// a second, newer layer so the sample version is no longer the only one
	newer := filepath.Join(bundleDir, "2027-01")
	if err := os.MkdirAll(newer, 0o755); err != nil {
		t.Fatalf("mkdir newer layer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(newer, "versions.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatalf("write newer versions.yaml: %v", err)
	}
	code := run([]string{"remove", "--version", "2026-05-17", "--bundle", bundleDir}, io.Discard)
	if code != 0 {
		t.Fatalf("run remove: exit code %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2026-05-17")); !os.IsNotExist(err) {
		t.Fatal("layer 2026-05-17 still present after remove")
	}
}

func TestRunRemoveRefusesANonOldestLayer(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	// an OLDER layer, so the sample version is not the oldest
	older := filepath.Join(bundleDir, "2020-01")
	if err := os.MkdirAll(older, 0o755); err != nil {
		t.Fatalf("mkdir older layer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(older, "versions.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatalf("write older versions.yaml: %v", err)
	}
	if code := run([]string{"remove", "--version", "2026-05-17", "--bundle", bundleDir}, io.Discard); code == 0 {
		t.Fatal("remove of a non-oldest layer: want non-zero exit code")
	}
}

// --- retire subcommand ---

func TestRunRetireScaffoldsAnOverride(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	// add a newer layer so the sample is not the current version
	newer := filepath.Join(bundleDir, "2027-01")
	if err := os.MkdirAll(newer, 0o755); err != nil {
		t.Fatalf("mkdir newer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(newer, "versions.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatalf("write versions.yaml: %v", err)
	}
	code := run([]string{"retire", "--version", "2026-05-17", "--bundle", bundleDir}, io.Discard)
	if code != 0 {
		t.Fatalf("retire: exit code %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "resolution.yaml")); err != nil {
		t.Fatalf("resolution.yaml not created: %v", err)
	}
}

func TestRunRetireMissingFlags(t *testing.T) {
	// Missing --version: must return exit 2.
	bundleDir := t.TempDir()
	if code := run([]string{"retire", "--bundle", bundleDir}, io.Discard); code != 2 {
		t.Fatalf("retire without --version: exit %d, want 2", code)
	}
	// Missing --bundle: must return exit 2.
	if code := run([]string{"retire", "--version", "2024-01"}, io.Discard); code != 2 {
		t.Fatalf("retire without --bundle: exit %d, want 2", code)
	}
}

func TestRunRetireRefusesCurrentVersion(t *testing.T) {
	bundleDir := t.TempDir()
	// single layer — that version is the current; retire should fail
	layer := filepath.Join(bundleDir, "2026-05-17")
	if err := os.MkdirAll(layer, 0o755); err != nil {
		t.Fatalf("mkdir layer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(layer, "versions.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatalf("write versions.yaml: %v", err)
	}
	if code := run([]string{"retire", "--version", "2026-05-17", "--bundle", bundleDir}, io.Discard); code == 0 {
		t.Fatal("retire of the only/current layer: want non-zero exit code")
	}
}

// --- verify subcommand ---

func TestRunVerifySucceedsOnGoodBundle(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	if code := run([]string{"verify", "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("verify good bundle: exit %d, want 0", code)
	}
}

func TestRunVerifyFailsOnBrokenBundle(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	// Write a resolution.yaml that names a nonexistent version.
	res := []byte(`version: 1
overrides:
  - contract_version: "9999-99"
    transform:
      target: "2026-05-17"
      request: []
      response: []
`)
	if err := os.WriteFile(filepath.Join(bundleDir, "resolution.yaml"), res, 0o644); err != nil {
		t.Fatalf("write resolution.yaml: %v", err)
	}
	if code := run([]string{"verify", "--bundle", bundleDir}, io.Discard); code == 0 {
		t.Fatal("verify on a broken bundle: want non-zero exit code")
	}
}

func TestRunVerifyMissingFlag(t *testing.T) {
	if code := run([]string{"verify"}, io.Discard); code != 2 {
		t.Fatalf("verify without --bundle: exit %d, want 2", code)
	}
}

// TestRunVerifyUsageAdvertisesArchiveForm confirms the usage line printed
// when --bundle is missing names both forms the subcommand accepts — a
// directory and a packed archive — so a caller does not have to read the
// flag help to discover the archive form.
func TestRunVerifyUsageAdvertisesArchiveForm(t *testing.T) {
	var buf bytes.Buffer
	if code := run([]string{"verify"}, &buf); code != 2 {
		t.Fatalf("verify without --bundle: exit %d, want 2", code)
	}
	got := buf.String()
	if !strings.Contains(got, "archive") {
		t.Errorf("verify usage does not advertise the packed archive form:\n%s", got)
	}
}

// --- draft-shim subcommand ---

func writeDriftPair(t *testing.T) (bundleDir, fromVer, toVer string) {
	t.Helper()
	return writeDriftPairWithRequestFields(t, "userName", "user_name")
}

func writeDriftPairWithRequestFields(t *testing.T, fromField, toField string) (bundleDir, fromVer, toVer string) {
	t.Helper()
	bundleDir = t.TempDir()
	fromVer = "2024-01"
	toVer = "2024-06"
	for _, layer := range []struct{ name, body string }{
		{fromVer, `{"openapi":"3.0.0","info":{"title":"t","version":"` + fromVer + `"},
"paths":{"/v/echo":{"post":{
"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}},
"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Resp"}}}}}}}},
"components":{"schemas":{
"Req":{"type":"object","properties":{"` + fromField + `":{"type":"string"}}},
"Resp":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}}`},
		{toVer, `{"openapi":"3.0.0","info":{"title":"t","version":"` + toVer + `"},
"paths":{"/v/echo":{"post":{
"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}},
"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Resp"}}}}}}}},
"components":{"schemas":{
"Req":{"type":"object","properties":{"` + toField + `":{"type":"string"}}},
"Resp":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}}`},
	} {
		dir := filepath.Join(bundleDir, layer.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "openapi.json"), []byte(layer.body), 0o600); err != nil {
			t.Fatalf("write %s/openapi.json: %v", dir, err)
		}
	}
	return bundleDir, fromVer, toVer
}

func TestRunDraftShimEmitsYAMLToStdout(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	var out bytes.Buffer
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer},
		io.Discard, &out)
	if code != 0 {
		t.Fatalf("draft-shim: exit %d, want 0", code)
	}
	if !strings.Contains(out.String(), `- rename: { from: "userName", to: "user_name" }`) {
		t.Errorf("rendered YAML missing the confident case-rename:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `target: "`+toVer+`"`) {
		t.Errorf("rendered YAML missing target=%q:\n%s", toVer, out.String())
	}
}

func TestRunDraftShimWritesOutFile(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	outPath := filepath.Join(t.TempDir(), "draft.yaml")
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--out", outPath},
		io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("draft-shim: exit %d, want 0", code)
	}
	body, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read %s: %v", outPath, err)
	}
	if !strings.Contains(string(body), "- contract_version: \""+fromVer+"\"") {
		t.Errorf("--out file missing contract_version header:\n%s", body)
	}
}

func TestRunDraftShimStrictSurfacesCandidate(t *testing.T) {
	// userName ↔ user_name is a confident case-rename in default mode.
	// --strict refuses the auto-match and renders the candidates block.
	bundleDir, fromVer, toVer := writeDriftPair(t)
	var out bytes.Buffer
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--strict"},
		io.Discard, &out)
	if code != 0 {
		t.Fatalf("draft-shim --strict: exit %d, want 0", code)
	}
	if !strings.Contains(out.String(), "# AMBIGUOUS pair") {
		t.Errorf("strict mode should emit a candidates block:\n%s", out.String())
	}
	if strings.Contains(out.String(), `      - rename:`) {
		t.Errorf("strict mode should not emit a confident rename outside the comment lane:\n%s", out.String())
	}
}

func TestRunDraftShimRenameIntentWinsOverStrict(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	intentPath := filepath.Join(t.TempDir(), "renames.yaml")
	intent := []byte("version: 1\nrenames:\n  - from: userName\n    to: user_name\n")
	if err := os.WriteFile(intentPath, intent, 0o600); err != nil {
		t.Fatalf("write rename intent: %v", err)
	}
	var out bytes.Buffer
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--strict", "--rename-intent", intentPath},
		io.Discard, &out)
	if code != 0 {
		t.Fatalf("draft-shim --strict --rename-intent: exit %d", code)
	}
	if !strings.Contains(out.String(), `      - rename: { from: "userName", to: "user_name" }`) {
		t.Errorf("rendered YAML missing intent-selected rename:\n%s", out.String())
	}
	if strings.Contains(out.String(), "# AMBIGUOUS pair") {
		t.Errorf("intent-selected rename must not leave a candidates block:\n%s", out.String())
	}
}

func TestRunDraftShimRejectsOutOfRangeRenameConfidence(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	if code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--rename-confidence", "1.1"},
		io.Discard, io.Discard); code != 1 {
		t.Fatalf("draft-shim out-of-range confidence: exit %d, want 1", code)
	}
}

func TestRunDraftShimRenameConfidenceAcceptsSimilarNames(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPairWithRequestFields(t, "deliveryState", "deliveryStatus")
	var out bytes.Buffer
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--rename-confidence", "0.8"},
		io.Discard, &out)
	if code != 0 {
		t.Fatalf("draft-shim --rename-confidence: exit %d, want 0", code)
	}
	for _, want := range []string{
		"# CONFIDENT: name-similarity:",
		`- rename: { from: "deliveryState", to: "deliveryStatus" }`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("draft-shim --rename-confidence output missing %q:\n%s", want, out.String())
		}
	}
}

// TestRunDraftShimRenameConfidenceZeroAcceptsAnyNameChange confirms the lower
// boundary: at --rename-confidence 0 the threshold accepts any same-type pair
// regardless of normalized name distance, producing a confident rename where
// the default threshold would emit an ambiguous candidate block.
func TestRunDraftShimRenameConfidenceZeroAcceptsAnyNameChange(t *testing.T) {
	// "alpha" and "zeta" have low Levenshtein similarity; the default
	// threshold (1.0) would not auto-match them as a rename.
	bundleDir, fromVer, toVer := writeDriftPairWithRequestFields(t, "alpha", "zeta")
	var out bytes.Buffer
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--rename-confidence", "0"},
		io.Discard, &out)
	if code != 0 {
		t.Fatalf("draft-shim --rename-confidence 0: exit %d, want 0", code)
	}
	if !strings.Contains(out.String(), `- rename: { from: "alpha", to: "zeta" }`) {
		t.Errorf("confidence=0 should emit a confident rename for any same-type pair:\n%s", out.String())
	}
	if strings.Contains(out.String(), "# AMBIGUOUS pair") {
		t.Errorf("confidence=0 should not leave a candidates block:\n%s", out.String())
	}
}

// TestRunDraftShimRenameIntentRejectsMalformedYAML confirms that an intent
// file that is not valid YAML causes exit 1, not exit 2 from an unknown flag.
func TestRunDraftShimRenameIntentRejectsMalformedYAML(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	intentPath := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(intentPath, []byte("not: [valid: yaml"), 0o600); err != nil {
		t.Fatalf("write intent file: %v", err)
	}
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--rename-intent", intentPath},
		io.Discard, io.Discard)
	if code != 1 {
		t.Fatalf("draft-shim with malformed intent YAML: exit %d, want 1", code)
	}
}

// TestRunDraftShimRenameIntentRejectsUnsupportedVersion confirms that an
// intent file whose version field is not 1 causes exit 1.
func TestRunDraftShimRenameIntentRejectsUnsupportedVersion(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	intentPath := filepath.Join(t.TempDir(), "v2.yaml")
	if err := os.WriteFile(intentPath, []byte("version: 2\nrenames:\n  - from: userName\n    to: user_name\n"), 0o600); err != nil {
		t.Fatalf("write intent file: %v", err)
	}
	code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--rename-intent", intentPath},
		io.Discard, io.Discard)
	if code != 1 {
		t.Fatalf("draft-shim with unsupported intent version: exit %d, want 1", code)
	}
}

func TestRunDraftShimMissingFlags(t *testing.T) {
	if code := runDraftShim([]string{"--bundle", t.TempDir()}, io.Discard, io.Discard); code != 2 {
		t.Fatalf("missing --from/--to: exit %d, want 2", code)
	}
}

// TestRunDraftShimUsageAdvertisesArchiveForm confirms the usage line names
// both the directory and packed-archive forms the subcommand accepts.
func TestRunDraftShimUsageAdvertisesArchiveForm(t *testing.T) {
	var buf bytes.Buffer
	if code := runDraftShim(nil, &buf, io.Discard); code != 2 {
		t.Fatalf("draft-shim without flags: exit %d, want 2", code)
	}
	got := buf.String()
	if !strings.Contains(got, "archive") {
		t.Errorf("draft-shim usage does not advertise the packed archive form:\n%s", got)
	}
}

func TestRunDraftShimMissingLayer(t *testing.T) {
	bundleDir, _, toVer := writeDriftPair(t)
	if code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", "9999-99", "--to", toVer},
		io.Discard, io.Discard); code != 1 {
		t.Fatalf("missing from-layer: exit %d, want 1", code)
	}
}

// TestRunDraftShimRoutesThroughDispatcher confirms that the top-level run()
// dispatcher forwards the draft-shim subcommand to runDraftShim and that
// runDraftShim's work product actually arrives on disk. Exit code zero alone
// would pass even if the dispatcher branch returned immediately without
// calling runDraftShim, so the test also opens the --out file and looks for
// the expected target contract version and rename stanza.
func TestRunDraftShimRoutesThroughDispatcher(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	outPath := filepath.Join(t.TempDir(), "out.yaml")
	code := run([]string{"draft-shim", "--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--out", outPath}, io.Discard)
	if code != 0 {
		t.Fatalf("run draft-shim via dispatcher: exit %d, want 0", code)
	}
	body, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read dispatcher --out file: %v", err)
	}
	for _, want := range []string{
		`target: "` + toVer + `"`,
		`- rename: { from: "userName", to: "user_name" }`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("dispatcher --out file missing %q\n--- output ---\n%s", want, body)
		}
	}
}

// TestRunDraftShimRejectsNegativeRenameConfidence confirms the lower bound of
// the --rename-confidence range: a value below 0 must return exit 1, mirroring
// the rejection already tested for values above 1.
func TestRunDraftShimRejectsNegativeRenameConfidence(t *testing.T) {
	bundleDir, fromVer, toVer := writeDriftPair(t)
	if code := runDraftShim(
		[]string{"--bundle", bundleDir, "--from", fromVer, "--to", toVer, "--rename-confidence", "-0.1"},
		io.Discard, io.Discard); code != 1 {
		t.Fatalf("draft-shim negative confidence: exit %d, want 1", code)
	}
}

// --- verify: candidates-block check ---

func TestRunVerifyRefusesUnresolvedCandidatesBlock(t *testing.T) {
	in := writeSampleOpenAPI(t)
	bundleDir := t.TempDir()
	if code := run([]string{"add", "--openapi", in, "--bundle", bundleDir}, io.Discard); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	res := []byte(`version: 1
overrides:
  - contract_version: "2026-05-17"
    transform:
      request:
        # AMBIGUOUS pair "text" ↔ "message" (same-type:string).
        # OPTION A — interpret as a rename:
        # - rename: { from: "text", to: "message" }
        # OPTION B — interpret as separate add + remove:
        # - default: { field: "message", value: "" }
`)
	if err := os.WriteFile(filepath.Join(bundleDir, "resolution.yaml"), res, 0o644); err != nil {
		t.Fatalf("write resolution.yaml: %v", err)
	}
	if code := run([]string{"verify", "--bundle", bundleDir}, io.Discard); code == 0 {
		t.Fatal("verify on an unresolved-candidates resolution.yaml: want non-zero exit code")
	}
}
