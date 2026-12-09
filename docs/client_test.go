// Package docs_test exercises the client guide against a layer produced by add.
package docs_test

import (
	"bytes"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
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
			importPattern: `\bimport\s*\{([^{}]+)\}\s*from\s*"(\./[^"]+)"`,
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
			importPattern: `(?m)^mod\s+(\w+)\s*\{\s*include!\(concat!\(env!\("CARGO_MANIFEST_DIR"\),\s*"([^"]+)"\)\);\s*\}`,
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
			if len(match) == 0 || match[len(match)-1] != tc.importName {
				t.Fatalf("HTTP example import %q must name generated file %s (expected %q)", match, tc.generatedFile, tc.importName)
			}
			if tc.generator == "es" {
				bindings := strings.Split(match[1], ",")
				for _, schema := range []string{"CreateItemRequestSchema", "CreateItemResponseSchema"} {
					if !slices.ContainsFunc(bindings, func(binding string) bool { return strings.TrimSpace(binding) == schema }) {
						t.Fatalf("HTTP example must import %s from %s", schema, tc.importName)
					}
				}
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
				mkdirArgs := strings.Fields(setup)[1:]
				if mkdir, err := exec.LookPath("mkdir"); err == nil {
					runCommand(t, dir, exec.Command(mkdir, mkdirArgs...))
				} else {
					// Native Windows may only provide mkdir as a shell builtin.
					if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(mkdirArgs[1])), 0o755); err != nil {
						t.Fatal(err)
					}
				}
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
				case "es":
					t.Run("compile", func(t *testing.T) { buildTypeScriptExample(t, dir, example) })
				case "go":
					buildGoExample(t, dir, example)
				case "python":
					t.Run("import", func(t *testing.T) { importPythonExample(t, dir, example) })
				case "prost":
					t.Run("compile", func(t *testing.T) { buildRustImports(t, dir, example) })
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
		for line := range strings.SplitSeq(strings.ReplaceAll(code, "\\\n", ""), "\n") {
			command := strings.Join(strings.Fields(line), " ")
			if command == "" || strings.HasPrefix(command, "#") {
				continue
			}
			if strings.HasPrefix(command, "protoc ") && strings.Contains(command, flag) {
				return command, previous
			}
			previous = command
		}
	}
	return "", ""
}

func TestDocumentedProtocFindsSetup(t *testing.T) {
	for _, tc := range []struct {
		name, setup, want string
	}{
		{"single line", "mkdir -p gen", "mkdir -p gen"},
		{"blank line after setup", "mkdir -p gen\n", "mkdir -p gen"},
		{"comment after setup", "mkdir -p gen\n  # Generate the client", "mkdir -p gen"},
		{"indented continuation", "mkdir -p\\\n  gen", "mkdir -p gen"},
		{"unindented continuation", "mkdir -p\\\ngen", "mkdir -pgen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guide := "```bash\n" + tc.setup + "\nprotoc --python_out=./gen \\\n  items.proto\n```"
			command, setup := documentedProtoc(guide, " --python_out=")
			checkCommand(t, command, "protoc --python_out=./gen items.proto")
			checkCommand(t, setup, tc.want)
		})
	}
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

func buildTypeScriptExample(t *testing.T, dir, example string) {
	t.Helper()
	requireTool(t, "tsc")
	plugin, err := exec.LookPath("protoc-gen-es")
	if err != nil {
		t.Fatal(err)
	}
	plugin, err = filepath.EvalSymlinks(plugin)
	if err != nil {
		t.Fatal(err)
	}

	// Find the installed runtime alongside the npm generator, including hoisted packages.
	const runtime = "node_modules/@bufbuild/protobuf"
	var installed string
	for parent := filepath.Dir(plugin); ; parent = filepath.Dir(parent) {
		candidate := filepath.Join(parent, filepath.FromSlash(runtime))
		if _, err := os.Stat(filepath.Join(candidate, "package.json")); err == nil {
			installed = candidate
			break
		}
		if parent == filepath.Dir(parent) {
			t.Skip("TypeScript protobuf runtime is unavailable near protoc-gen-es")
		}
	}
	link := filepath.Join(dir, filepath.FromSlash(runtime))
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(installed, link); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "src", "client.ts"), []byte(example))
	runCommand(t, dir, exec.Command("tsc", "--noEmit", "--target", "ES2022", "--module", "node16", "src/client.ts"))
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

func importPythonExample(t *testing.T, dir, example string) {
	t.Helper()
	requireTool(t, "python3")
	if err := exec.Command("python3", "-c", "import google.protobuf").Run(); err != nil {
		t.Skip("Python protobuf runtime is unavailable")
	}
	// The HTTP function is never called, so its requests dependency is optional.
	source := strings.Replace(example, "\nimport requests\n", "\n\n", 1)
	const check = `
items_pb2.CreateItemRequest(name="example")
items_pb2.CreateItemResponse(id="example")
`
	runCommand(t, dir, exec.Command("python3", "-c", source+"\n"+check))
}

func buildRustImports(t *testing.T, dir, example string) {
	t.Helper()
	requireTool(t, "cargo")
	const manifest = `[package]
name = "wavefront-client-example"
version = "0.0.0"
edition = "2021"

[dependencies]
prost = "0.14"
`
	// Keep the module and imports in their original context. The HTTP code
	// starts at the URL constant and uses a separate dependency.
	source, _, _ := strings.Cut(example, "\nconst WAVEFRONT_URL:")
	source = strings.Replace(source, "\nuse reqwest::header::{HeaderMap, HeaderValue};\n", "\n\n", 1)
	const messageTypes = "pub fn message_types(_: CreateItemRequest, _: CreateItemResponse) {}\n"
	writeFile(t, filepath.Join(dir, "Cargo.toml"), []byte(manifest))
	writeFile(t, filepath.Join(dir, "src", "lib.rs"), []byte(source+"\n"+messageTypes))
	cmd := exec.Command("cargo", "check", "--offline")
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		if bytes.HasPrefix(output, []byte("error: no matching package named ")) ||
			bytes.HasPrefix(output, []byte("error: failed to select a version for the requirement ")) ||
			bytes.Contains(output, []byte("attempting to make an HTTP request, but --offline was specified")) {
			t.Skipf("Rust dependencies are unavailable offline:\n%s", output)
		}
		t.Fatalf("cargo check --offline: %v\n%s", err, output)
	}
}

func runCommand(t *testing.T, dir string, cmd *exec.Cmd) []byte {
	t.Helper()
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s%s", strings.Join(cmd.Args, " "), err, output, stderr.Bytes())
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
