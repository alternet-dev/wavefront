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
	const protoFile = "wavefront/gen/2024_11.proto"
	for _, tc := range []struct {
		lang, generator, outDir, generatedFile string
		options                                []string
	}{
		{"TypeScript", "es", "src/gen", "wavefront/gen/2024_11_pb.ts", []string{"--es_opt=target=ts,import_extension=none"}},
		{"Go", "go", "gen", "wavefront/gen/2024_11.pb.go", []string{
			"--go_opt=paths=source_relative",
			"--go_opt=M" + protoFile + "=example.com/myapp/gen/wavefront/gen",
		}},
		{"Python", "python", "gen", "wavefront/gen/2024_11_pb2.py", nil},
		{"Rust", "prost", "src/generated", "wavefront.gen.v2024_11.rs", []string{"--prost_opt=flat_output_dir"}},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			// Compare the guide as text. Only test-owned arguments reach protoc.
			args := []string{
				"--descriptor_set_in=./bundle/core-api/2024-11/descriptors.binpb",
				"--" + tc.generator + "_out=./" + tc.outDir,
			}
			args = append(args, tc.options...)
			args = append(args, protoFile)
			want := "protoc " + strings.Join(args, " ")
			if got := documentedProtoc(string(guide), tc.generator); got != want {
				t.Fatalf("documented command for %s:\n got %q\nwant %q", tc.lang, got, want)
			}
			tools := []string{"protoc"}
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
			outDir := filepath.Join(dir, tc.outDir)
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("protoc", args...)
			cmd.Dir = dir
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate %s types: %v\n%s", tc.lang, err, output)
			}
			outputPath := filepath.Join(outDir, tc.generatedFile)
			generated, err := os.Stat(outputPath)
			if err != nil {
				t.Fatal(err)
			}
			if !generated.Mode().IsRegular() || generated.Size() == 0 {
				t.Errorf("expected a nonempty generated file at %s", outputPath)
			}
		})
	}
}

func documentedProtoc(guide, generator string) string {
	for _, block := range strings.Split(guide, "```bash\n")[1:] {
		code, _, closed := strings.Cut(block, "\n```")
		if !closed {
			continue
		}
		for line := range strings.SplitSeq(strings.ReplaceAll(code, "\\\n", ""), "\n") {
			command := strings.Join(strings.Fields(line), " ")
			if strings.HasPrefix(command, "protoc ") && strings.Contains(command, " --"+generator+"_out=") {
				return command
			}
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
