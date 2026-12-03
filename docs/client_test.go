// Package docs_test exercises the client guide against a layer produced by add.
package docs_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundlegen"
)

func TestClientCodegenExamples(t *testing.T) {
	guide, err := os.ReadFile("client.md")
	if err != nil {
		t.Fatal(err)
	}
	const spec = `{
		"openapi":"3.0.0","info":{"title":"items","version":"2024-11"},
		"paths":{"/v3/items":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/CreateItemRequest"}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/CreateItemResponse"}}}}}
		}}},
		"components":{"schemas":{
			"CreateItemRequest":{"type":"object","properties":{"name":{"type":"string"}}},
			"CreateItemResponse":{"type":"object","properties":{"id":{"type":"string"}}}
		}}
	}`
	source := filepath.Join(t.TempDir(), "openapi.json")
	if err := os.WriteFile(source, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ lang, generator, output string }{
		{"TypeScript", "es", "src/gen/wavefront/gen/2024_11_pb.ts"},
		{"Go", "go", "gen/wavefront/gen/2024_11.pb.go"},
		{"Python", "python", "gen/wavefront/gen/2024_11_pb2.py"},
		{"Rust", "prost", "src/generated/wavefront.gen.v2024_11.rs"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			// Run the generation block, leaving installation to the developer.
			recipe := documentedProtoc(string(guide), tc.generator)
			if recipe == "" {
				t.Fatalf("missing protoc recipe for %s", tc.lang)
			}
			tools := []string{"bash", "protoc"}
			if tc.generator != "python" {
				tools = append(tools, "protoc-gen-"+tc.generator)
			}
			for _, tool := range tools {
				if _, err := exec.LookPath(tool); err != nil {
					t.Skipf("%s is unavailable", tool)
				}
			}
			dir := t.TempDir()
			if err := bundlegen.Add(source, filepath.Join(dir, "bundle", "core-api"), false); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-eu", "-c", recipe)
			cmd.Dir = dir
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate %s types: %v\n%s", tc.lang, err, output)
			}
			generated, err := os.Stat(filepath.Join(dir, tc.output))
			if err != nil {
				t.Fatal(err)
			}
			if !generated.Mode().IsRegular() || generated.Size() == 0 {
				t.Errorf("expected a nonempty generated file at %s", tc.output)
			}
		})
	}
}

func documentedProtoc(guide, generator string) string {
	for _, block := range strings.Split(guide, "```bash\n")[1:] {
		code, _, _ := strings.Cut(block, "\n```")
		if strings.Contains(code, "--"+generator+"_out=") {
			return code
		}
	}
	return ""
}

func TestDocumentedProtocIgnoresSetup(t *testing.T) {
	const guide = "```bash\nmkdir -p gen\nprotoc --python_out=./gen \\\n  items.proto\n```"
	const want = "protoc --python_out=./gen items.proto"
	if got := documentedProtoc(guide, "python"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
