//go:build darwin || linux

package bundlegen_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundlegen"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func TestLifecycleWriteFailure(t *testing.T) {
	t.Run("Add", func(t *testing.T) {
		dir := t.TempDir()
		runWithBundleWriteLimit(t, "add", dir, writeOpenAPI(t, sampleOpenAPI))
		assertBundleRoot(t, dir)
	})
	t.Run("AddForce", func(t *testing.T) {
		dir := t.TempDir()
		in := writeOpenAPI(t, sampleOpenAPI)
		if err := bundlegen.Add(in, dir, false); err != nil {
			t.Fatal(err)
		}
		const version = "2026-05-17"
		layer := filepath.Join(dir, version)
		before := map[string][]byte{}
		for _, file := range []string{"openapi.json", "descriptors.binpb", "versions.yaml"} {
			before[file] = readLifecycleFile(t, filepath.Join(layer, file))
		}
		runWithBundleWriteLimit(t, "force", dir, in)
		assertBundleRoot(t, dir, version)
		for name, want := range before {
			if got := readLifecycleFile(t, filepath.Join(layer, name)); !bytes.Equal(got, want) {
				t.Errorf("%s changed after failed Add --force", name)
			}
		}
		if _, err := bundle.Load(dir); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Retire", func(t *testing.T) {
		dir := t.TempDir()
		addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
		addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
		const original = "version: 1\noverrides: []\n"
		bundletest.WriteResolution(t, dir, original)
		runWithBundleWriteLimit(t, "retire", dir, "")
		assertBundleRoot(t, dir, "1.0.0", "2.0.0", "resolution.yaml")
		if string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))) != original {
			t.Error("resolution.yaml changed after failed Retire")
		}
		if _, err := bundle.Load(dir); err != nil {
			t.Fatal(err)
		}
	})
}

func assertBundleRoot(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Name() == bundle.TemporaryEntryPrefix+"edit-lock" && entry.IsDir() {
			if _, err := os.Lstat(filepath.Join(dir, entry.Name(), "held")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("portable lock still held after failed write: %v", err)
			}
			continue
		}
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("bundle entries = %v, want %v", names, want)
	}
}

func runWithBundleWriteLimit(t *testing.T, operation, dir, input string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLifecycleWriteLimitHelper$")
	cmd.Env = append(os.Environ(), "WAVEFRONT_TEST_WRITE="+operation, "WAVEFRONT_TEST_BUNDLE="+dir, "WAVEFRONT_TEST_OPENAPI="+input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("exercise write failure: %v\n%s", err, out)
	}
}

func TestLifecycleWriteLimitHelper(t *testing.T) {
	operation := os.Getenv("WAVEFRONT_TEST_WRITE")
	if operation == "" {
		return
	}
	// Limit writes in this process only, even when tests run as root.
	signal.Ignore(unix.SIGXFSZ)
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 64, Max: 64}); err != nil {
		t.Fatal(err)
	}
	dir, input := os.Getenv("WAVEFRONT_TEST_BUNDLE"), os.Getenv("WAVEFRONT_TEST_OPENAPI")
	var err error
	if operation == "retire" {
		err = bundlegen.Retire(dir, "1.0.0")
	} else {
		err = bundlegen.Add(input, dir, operation == "force")
	}
	if !errors.Is(err, unix.EFBIG) {
		t.Fatalf("%s error = %v, want file size limit error", operation, err)
	}
}

func TestLifecycleRetireRefusesReadOnlyManifest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged editor")
	}
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	const original = "version: 1 # existing manifest\n"
	bundletest.WriteResolution(t, dir, original)
	manifest := filepath.Join(dir, "resolution.yaml")
	if err := os.Chmod(manifest, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Retire(dir, "1.0.0"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("Retire = %v, want a manifest permission error", err)
	}
	if got := string(readLifecycleFile(t, manifest)); got != original {
		t.Error("retirement replaced the read-only manifest")
	}
}

func TestLifecycleRetirePreservesOperatorEdit(t *testing.T) {
	testLifecyclePreservesOperatorEdit(t, bundlegen.Retire, "1.0.0")
}

func TestLifecycleRemovePreservesOperatorEdit(t *testing.T) {
	testLifecyclePreservesOperatorEdit(t, bundlegen.Remove, "2.0.0")
}

func testLifecyclePreservesOperatorEdit(t *testing.T, edit func(string, string) error, validationLayer string) {
	t.Helper()
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	openapi := filepath.Join(dir, validationLayer, "openapi.json")
	raw := readLifecycleFile(t, openapi)
	if err := os.Remove(openapi); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(openapi, 0o600); err != nil {
		t.Fatal(err)
	}
	initial := "version: 1\n"
	if validationLayer == "2.0.0" {
		initial += "overrides: [{contract_version: 1.0.0, route: {target: legacy}}]\n"
	}
	bundletest.WriteResolution(t, dir, initial)
	result := make(chan error, 1)
	go func() { result <- edit(dir, "1.0.0") }()
	var fd int
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		fd, err = unix.Open(openapi, unix.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		select {
		case editErr := <-result:
			t.Fatalf("Edit stopped before validation: %v", editErr)
		default:
		}
		if !errors.Is(err, unix.ENXIO) || time.Now().After(deadline) {
			t.Fatalf("wait for validation to open layer: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	file := os.NewFile(uintptr(fd), openapi)
	defer file.Close()
	const saved = "# operator edit\nversion: 1\n"
	bundletest.WriteResolution(t, dir, saved)
	if _, err := file.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "resolution.yaml changed") {
			t.Errorf("Edit returned %v, want a resolution conflict", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Edit did not return")
	}
	if _, err := os.Stat(filepath.Join(dir, "1.0.0", "versions.yaml")); err != nil {
		t.Errorf("operator edit displaced the live layer: %v", err)
	}
	if got := string(readLifecycleFile(t, filepath.Join(dir, "resolution.yaml"))); got != saved {
		t.Errorf("operator edit was overwritten: %q", got)
	}
}

func TestLifecyclePreservesResolutionOwnership(t *testing.T) {
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	bundletest.WriteResolution(t, dir, "version: 1\n")
	path := filepath.Join(dir, "resolution.yaml")
	var original unix.Stat_t
	if err := unix.Stat(path, &original); err != nil {
		t.Fatal(err)
	}
	uid, gid := 65534, 65534
	if os.Geteuid() != 0 {
		groups, err := os.Getgroups()
		if err != nil {
			t.Fatal(err)
		}
		group := slices.IndexFunc(groups, func(group int) bool { return group != int(original.Gid) })
		if group < 0 {
			t.Skip("test requires a supplementary group or root")
		}
		uid, gid = -1, groups[group]
	}
	if err := os.Chown(path, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(path, &original); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Retire(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	var got unix.Stat_t
	if err := unix.Stat(path, &got); err != nil {
		t.Fatal(err)
	}
	if got.Uid != original.Uid || got.Gid != original.Gid || got.Mode != original.Mode {
		t.Errorf("resolution owner, group or mode changed: before %d:%d %o, after %d:%d %o",
			original.Uid, original.Gid, original.Mode, got.Uid, got.Gid, got.Mode)
	}
}

func TestLifecycleRecoversRemovalWithCurrentResolutionMode(t *testing.T) {
	dir := t.TempDir()
	const old, current = "1.0.0", "2.0.0"
	addLifecycleLayer(t, dir, old, "/v3/echo")
	addLifecycleLayer(t, dir, current, "/v3/echo")
	const original = "version: 1\noverrides: [{contract_version: 1.0.0, route: {target: legacy}}]\n"
	revised, err := bundle.ResolutionWithoutVersion([]byte(original), old)
	if err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, dir, original)
	manifest := filepath.Join(dir, "resolution.yaml")
	if err := os.Chmod(manifest, 0o660); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, string(revised))
	if err := os.Chmod(filepath.Join(stage, "resolution.yaml"), 0o660); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), old, []byte(original), revised); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, old), filepath.Join(stage, "layer")); err != nil {
		t.Fatal(err)
	}
	const currentMode = 0o640
	if err := os.Chmod(manifest, currentMode); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, old); err != nil {
		t.Fatalf("retry Remove: %v", err)
	}
	info, err := os.Stat(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != currentMode {
		t.Errorf("recovered manifest has mode %o, want %o", got, currentMode)
	}
	if b, err := bundle.Load(dir); err != nil {
		t.Fatal(err)
	} else if got := b.Versions(); !slices.Equal(got, []string{current}) {
		t.Errorf("Versions = %v, want %s", got, current)
	}
}

func TestPackIgnoresPrivatePublishedReplacementBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions must prevent reads")
	}
	dir := t.TempDir()
	const version, route = "1.0.0", "/v3/current"
	addLifecycleLayer(t, dir, version, route)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"replacement")
	backup := filepath.Join(stage, bundle.PreviousLayerDirectory)
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(backup, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(backup, 0o755); err != nil {
			t.Error(err)
		}
	})
	if err := bundle.StageReplacement(openLifecycleTestRoot(t, dir), filepath.Base(stage), version); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Fatalf("Load installed layer: %v", err)
	}
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := bundlegen.Pack(dir, archive); err != nil {
		t.Fatalf("Pack installed layer: %v", err)
	}
	b, err := bundle.Load(archive)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Lookup(route, "POST", version); !ok {
		t.Error("packed bundle lost the installed layer's route")
	}
}

func TestLifecycleReportsBackupCleanupFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions must prevent cleanup")
	}
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	protected := filepath.Join(dir, "1.0.0", "read-only")
	if err := os.Mkdir(protected, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protected, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(protected, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stages, err := filepath.Glob(filepath.Join(dir, bundle.TemporaryEntryPrefix+"*", "layer", "read-only"))
		if err != nil {
			t.Error(err)
		}
		for _, path := range append(stages, protected) {
			if err := os.Chmod(path, 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
	})
	if err := bundlegen.Remove(dir, "1.0.0"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("Remove returned %v, want backup cleanup permission error", err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Error(err)
	}
}

func TestLifecycleIgnoresInaccessibleStagingDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions must prevent traversal")
	}
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"leftover")
	if err := os.Mkdir(stage, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(stage, 0o700); err != nil {
			t.Error(err)
		}
	})
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("Load: %v", err)
	}
	if err := bundlegen.Pack(dir, filepath.Join(t.TempDir(), "bundle.tar.gz")); err != nil {
		t.Errorf("Pack: %v", err)
	}
}

func TestLifecycleIgnoresUnreadableRecordWithoutBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions must prevent reads")
	}
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"incomplete")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage+".replace", []byte("1.0.0"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("Load: %v", err)
	}
	if err := bundlegen.Pack(dir, filepath.Join(t.TempDir(), "bundle.tar.gz")); err != nil {
		t.Errorf("Pack: %v", err)
	}
	// With a backup in the stage, the record decides which layer it belongs to.
	if err := os.Mkdir(filepath.Join(stage, bundle.PreviousLayerDirectory), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(dir); !errors.Is(err, os.ErrPermission) {
		t.Errorf("Load with an unreadable record for a backup: %v, want a permission error", err)
	}
}

func TestLifecycleRetriesAbandonedStageCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions must prevent deletion")
	}
	dir := t.TempDir()
	addLifecycleLayer(t, dir, "1.0.0", "/v3/echo")
	addLifecycleLayer(t, dir, "2.0.0", "/v3/echo")
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"abandoned")
	blocked := filepath.Join(stage, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "entry"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), "1.0.0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(blocked, 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	if err := bundlegen.Remove(dir, "1.0.0"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Remove returned %v, want a stage cleanup permission error", err)
	}
	if err := os.Chmod(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{stage, stage + ".remove.json"} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Errorf("the retry left abandoned removal state at %s: %v", name, err)
		}
	}
}

func TestLifecycleLoadsWhileLayersChange(t *testing.T) {
	dir := t.TempDir()
	const first, second = "/v3/echo", "/v3/updated"
	addLifecycleLayer(t, dir, "1.0.0", first)
	addLifecycleLayer(t, dir, "2.0.0", first)
	bundletest.WriteResolution(t, dir, "version: 1\noverrides: [{contract_version: 1.0.0, route: {target: partner-backend}}]\n")
	inputs := []string{lifecycleOpenAPI(t, "2.0.0", first), lifecycleOpenAPI(t, "2.0.0", second)}

	stop, started := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
			}
			b, err := bundle.Load(dir)
			if errors.Is(err, bundle.ErrDirectoryChanged) {
				continue
			}
			if err != nil {
				t.Errorf("load during lifecycle changes: %v", err)
				return
			}
			if c, ok := b.Lookup(first, "POST", "1.0.0"); ok && c.Target() != "partner-backend" {
				t.Error("the oldest layer lost its route before removal")
				return
			}
			_, foundFirst := b.Lookup(first, "POST", "2.0.0")
			_, foundSecond := b.Lookup(second, "POST", "2.0.0")
			if foundFirst == foundSecond {
				t.Error("expected one complete replacement generation")
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-finished
	}()
	<-started
	if err := bundlegen.Remove(dir, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := bundlegen.Add(inputs[i%2], dir, true); err != nil {
			t.Fatal(err)
		}
	}
}
