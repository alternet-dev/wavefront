// Package docs_test exercises the client guide against a layer produced by add.
package docs_test

import (
	"bytes"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundlegen"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	descriptorPath = "./bundle/core-api/2024-11/descriptors.binpb"
	consumerModule = "example.com/myapp"
)

func TestClientCodegenExamples(t *testing.T) {
	guide := string(readFile(t, "client.md"))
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
	fixture := t.TempDir()
	source := filepath.Join(fixture, "openapi.json")
	writeFile(t, source, []byte(spec))
	if err := bundlegen.Add(source, filepath.Join(fixture, "bundle", "core-api"), false); err != nil {
		t.Fatal(err)
	}
	descriptor := documentedSource(t, guide, fixture)
	protoFile := descriptor.GetName()
	stem := strings.TrimSuffix(protoFile, ".proto")
	goImport := consumerModule + "/" + path.Join("gen", path.Dir(stem))
	pythonModule := strings.ReplaceAll("gen/"+stem+"_pb2", "/", ".")
	rustFile := "src/generated/" + descriptor.GetPackage() + ".rs"
	_, httpGuide, _ := strings.Cut(guide, "\n## The HTTP layer\n")

	for _, tc := range []struct {
		lang, fence, generator, outDir, generatedFile string
		importPattern, importName                     string
		options                                       []string
	}{
		{
			lang: "TypeScript", fence: "typescript", generator: "es", outDir: "src/gen",
			generatedFile: "src/gen/" + stem + "_pb.ts",
			importPattern: `\bimport\s*\{\s*CreateItemRequestSchema,\s*CreateItemResponseSchema,?\s*\}\s*from\s*"([^"]+)"`,
			importName:    "./gen/" + stem + "_pb",
			options:       []string{"--es_opt=target=ts,import_extension=none"},
		},
		{
			lang: "Go", fence: "go", generator: "go", outDir: "gen",
			generatedFile: "gen/" + stem + ".pb.go",
			importPattern: `(?m)^\s*itemspb\s+"([^"]+)"`, importName: goImport,
			options: []string{"--go_opt=paths=source_relative", "--go_opt=M" + protoFile + "=" + goImport},
		},
		{
			lang: "Python", fence: "python", generator: "python", outDir: "gen",
			generatedFile: "gen/" + stem + "_pb2.py",
			importPattern: `(?m)^items_pb2\s*=\s*import_module\("([^"]+)"\)`, importName: pythonModule,
		},
		{
			lang: "Rust", fence: "rust", generator: "prost", outDir: "src/generated",
			generatedFile: rustFile,
			importPattern: `(?m)^\s*include!\(concat!\(env!\("CARGO_MANIFEST_DIR"\),\s*"([^"]+)"\)\)`,
			importName:    "/" + rustFile,
			options:       []string{"--prost_opt=flat_output_dir"},
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			outFlag := " --" + tc.generator + "_out="
			generate, setup := documentedProtoc(guide, outFlag)
			want := "protoc --descriptor_set_in=" + descriptorPath + outFlag + "./" + tc.outDir
			if len(tc.options) > 0 {
				want += " " + strings.Join(tc.options, " ")
			}
			checkCommand(t, generate, want+" "+protoFile)
			checkCommand(t, setup, "mkdir -p "+tc.outDir)

			_, example, _ := strings.Cut(httpGuide, "```"+tc.fence+"\n")
			example, _, _ = strings.Cut(example, "\n```")
			match := regexp.MustCompile(tc.importPattern).FindStringSubmatch(example)
			if len(match) == 0 || match[1] != tc.importName {
				t.Fatalf("HTTP example import %q must name generated file %s (expected %q)", match, tc.generatedFile, tc.importName)
			}

			t.Run("generate", func(t *testing.T) {
				requireTool(t, "protoc")
				if tc.generator != "python" {
					requireTool(t, "protoc-gen-"+tc.generator)
				}
				dir := t.TempDir()
				if err := os.CopyFS(filepath.Join(dir, "bundle"), os.DirFS(filepath.Join(fixture, "bundle"))); err != nil {
					t.Fatal(err)
				}
				// The guide commands have been checked against the fixture. Run their arguments directly.
				runCommand(t, dir, exec.Command("mkdir", strings.Fields(setup)[1:]...))
				runCommand(t, dir, exec.Command("protoc", strings.Fields(generate)[1:]...))
				outputPath := filepath.Join(dir, filepath.FromSlash(tc.generatedFile))
				generated, err := os.Stat(outputPath)
				if err != nil {
					t.Fatal(err)
				}
				if !generated.Mode().IsRegular() || generated.Size() == 0 {
					t.Fatalf("expected a nonempty generated file at %s", outputPath)
				}

				switch tc.generator {
				case "go":
					buildGoExample(t, dir, example)
				case "python":
					t.Run("import", func(t *testing.T) { importPythonExample(t, dir, match[1]) })
				}
			})
		})
	}
}

func documentedSource(t *testing.T, guide, dir string) *descriptorpb.FileDescriptorProto {
	t.Helper()
	decode, _ := documentedProtoc(guide, " --decode=")
	checkCommand(t, decode, "protoc --decode=google.protobuf.FileDescriptorSet google/protobuf/descriptor.proto < "+descriptorPath)
	command, input, _ := strings.Cut(decode, " < ")
	wire := readFile(t, filepath.Join(dir, filepath.FromSlash(input)))
	var set descriptorpb.FileDescriptorSet
	if _, err := exec.LookPath("protoc"); err == nil {
		cmd := exec.Command("protoc", strings.Fields(command)[1:]...)
		cmd.Stdin = bytes.NewReader(wire)
		if err := prototext.Unmarshal(runCommand(t, dir, cmd), &set); err != nil {
			t.Fatalf("parse decoded descriptor set: %v", err)
		}
	} else {
		t.Log("protoc is unavailable; using the binary descriptor to check the documented paths")
		if err := proto.Unmarshal(wire, &set); err != nil {
			t.Fatal(err)
		}
	}
	if len(set.GetFile()) != 1 || !strings.HasSuffix(set.GetFile()[0].GetName(), ".proto") {
		t.Fatalf("expected one .proto source in the descriptor set, got %v", set.GetFile())
	}
	return set.GetFile()[0]
}

func documentedProtoc(guide, flag string) (command, previous string) {
	for _, block := range strings.Split(guide, "```bash\n")[1:] {
		code, _, closed := strings.Cut(block, "\n```")
		if !closed {
			continue
		}
		previous := ""
		for line := range strings.SplitSeq(strings.ReplaceAll(code, "\\\n", " "), "\n") {
			command := strings.Join(strings.Fields(line), " ")
			if strings.HasPrefix(command, "protoc ") && strings.Contains(command, flag) {
				return command, previous
			}
			previous = command
		}
	}
	return "", ""
}

func TestDocumentedProtocFindsSetup(t *testing.T) {
	const guide = "```bash\nmkdir -p gen\nprotoc --python_out=./gen \\\n  items.proto\n```"
	command, setup := documentedProtoc(guide, " --python_out=")
	checkCommand(t, command, "protoc --python_out=./gen items.proto")
	checkCommand(t, setup, "mkdir -p gen")
}

func checkCommand(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("documented command:\n got %q\nwant %q", got, want)
	}
}

func requireTool(t *testing.T, tool string) {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s is unavailable", tool)
	}
}

func buildGoExample(t *testing.T, dir, example string) {
	t.Helper()
	mod := strings.Replace(string(readFile(t, "../go.mod")), "github.com/alternet-dev/wavefront", consumerModule, 1)
	writeFile(t, filepath.Join(dir, "go.mod"), []byte(mod))
	writeFile(t, filepath.Join(dir, "go.sum"), readFile(t, "../go.sum"))
	writeFile(t, filepath.Join(dir, "client.go"), []byte(example))
	cmd := exec.Command("go", "build", "-mod=readonly", ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOWORK=off")
	runCommand(t, dir, cmd)
}

func importPythonExample(t *testing.T, dir, module string) {
	t.Helper()
	requireTool(t, "python3")
	if err := exec.Command("python3", "-c", "import google.protobuf").Run(); err != nil {
		t.Skip("Python protobuf runtime is unavailable")
	}
	const check = `from importlib import import_module
import sys
messages = import_module(sys.argv[1])
messages.CreateItemRequest(name="example")
messages.CreateItemResponse(id="example")
`
	runCommand(t, dir, exec.Command("python3", "-c", check, module))
}

func runCommand(t *testing.T, dir string, cmd *exec.Cmd) []byte {
	t.Helper()
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(cmd.Args, " "), err, output)
	}
	return output
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
