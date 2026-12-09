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
	"testing"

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
