// Command wavefront-bundle builds and maintains the read-only wavefront
// bundle — a directory of immutable per-version layers. It is a thin
// subcommand dispatcher; all logic lives in internal/bundlegen so the e2e
// can drive it in-process.
//
// Usage:
//
//	wavefront-bundle add --openapi <file|url> --bundle <dir> [--force]
//	wavefront-bundle pack --bundle <dir> --out <file.tar.gz>
//	wavefront-bundle remove --version <id> --bundle <dir>
//	wavefront-bundle retire --version <id> --bundle <dir>
//	wavefront-bundle verify --bundle <dir-or-archive>
//	wavefront-bundle draft-shim --bundle <dir-or-archive> --from <id> --to <id> [--out <file>] [--strict] [--rename-confidence <0..1>] [--rename-intent <file>]
//	wavefront-bundle gen-types --bundle <dir> --out <dir> --plugin <name> [--version <id>] [--plugin-path <file>] [--opt <value> ...]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundlegen"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run dispatches a subcommand and returns a process exit code. Diagnostics go
// to errOut. It is the testable entry point — main is a thin os.Exit wrapper.
func run(args []string, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errOut, "usage: wavefront-bundle <add|pack|remove|retire|verify|draft-shim|gen-types> [flags]")
		return 2
	}
	switch args[0] {
	case "add":
		return runAdd(args[1:], errOut)
	case "pack":
		return runPack(args[1:], errOut)
	case "remove":
		return runRemove(args[1:], errOut)
	case "retire":
		return runRetire(args[1:], errOut)
	case "verify":
		return runVerify(args[1:], errOut)
	case "draft-shim":
		return runDraftShim(args[1:], errOut, os.Stdout)
	case "gen-types":
		return runGenTypes(args[1:], errOut, os.Stdout)
	default:
		fmt.Fprintf(errOut, "wavefront-bundle: unknown subcommand %q\n", args[0])
		return 2
	}
}

type repeatedFlag []string

func (f *repeatedFlag) String() string { return strings.Join(*f, ",") }

func (f *repeatedFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func runGenTypes(args []string, errOut, stdout io.Writer) int {
	fs := flag.NewFlagSet("gen-types", flag.ContinueOnError)
	fs.SetOutput(errOut)
	bundleDir := fs.String("bundle", "", "bundle directory to read")
	outDir := fs.String("out", "", "output directory (created if missing; must otherwise be empty)")
	version := fs.String("version", "", "pin to a contract version (default: latest)")
	plugin := fs.String("plugin", "", "protoc generator suffix, such as es, go, python, or prost")
	pluginPath := fs.String("plugin-path", "", "optional path to an external protoc-gen-<plugin> executable")
	var pluginOptions repeatedFlag
	fs.Var(&pluginOptions, "opt", "generator option; repeat for multiple values; {source} expands once per bundle source file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(errOut, "wavefront-bundle gen-types: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *bundleDir == "" || *outDir == "" || *plugin == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle gen-types --bundle <dir> --out <dir> --plugin <name> [--version <id>] [--plugin-path <file>] [--opt <value> ...]")
		return 2
	}
	result, err := bundlegen.GenTypes(bundlegen.GenTypesOptions{
		BundleDir:     *bundleDir,
		OutDir:        *outDir,
		Version:       *version,
		Plugin:        *plugin,
		PluginPath:    *pluginPath,
		PluginOptions: pluginOptions,
	})
	if err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle:", err)
		return 1
	}
	fmt.Fprintf(stdout,
		"gen-types: bundle=%s version=%s plugin=%s out=%s\n  emitted %d file(s)\n",
		result.BundleDir, result.Version, result.Plugin, result.OutDir, len(result.GeneratedFiles))
	return 0
}

func runPack(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	fs.SetOutput(errOut)
	bundleDir := fs.String("bundle", "", "canonical bundle directory to pack")
	out := fs.String("out", "", "gzip-compressed tar archive to write")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *bundleDir == "" || *out == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle pack --bundle <dir> --out <file.tar.gz>")
		return 2
	}
	if err := bundlegen.Pack(*bundleDir, *out); err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle pack:", err)
		return 1
	}
	return 0
}

func runAdd(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(errOut)
	openapi := fs.String("openapi", "", "source OpenAPI JSON: a file path or an http(s):// URL")
	bundleDir := fs.String("bundle", "", "bundle directory to add the layer into")
	force := fs.Bool("force", false, "overwrite an existing same-info.version layer dir (pre-commit iteration escape hatch; default refuses for frozen-layer safety)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *openapi == "" || *bundleDir == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle add --openapi <file|url> --bundle <dir> [--force]")
		return 2
	}
	if err := bundlegen.Add(*openapi, *bundleDir, *force); err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle add:", err)
		return 1
	}
	return 0
}

func runRemove(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	fs.SetOutput(errOut)
	version := fs.String("version", "", "the contract version (layer) to remove")
	bundleDir := fs.String("bundle", "", "bundle directory to remove the layer from")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version == "" || *bundleDir == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle remove --version <id> --bundle <dir>")
		return 2
	}
	if err := bundlegen.Remove(*bundleDir, *version); err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle remove:", err)
		return 1
	}
	return 0
}

func runRetire(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("retire", flag.ContinueOnError)
	fs.SetOutput(errOut)
	version := fs.String("version", "", "the contract version (layer) to retire")
	bundleDir := fs.String("bundle", "", "bundle directory containing the layer")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version == "" || *bundleDir == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle retire --version <id> --bundle <dir>")
		return 2
	}
	if err := bundlegen.Retire(*bundleDir, *version); err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle retire:", err)
		return 1
	}
	return 0
}

func runVerify(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(errOut)
	bundleDir := fs.String("bundle", "", "bundle directory or packed archive to verify")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *bundleDir == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle verify --bundle <dir-or-archive>")
		return 2
	}
	if err := bundlegen.Verify(*bundleDir); err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle verify:", err)
		return 1
	}
	return 0
}

func runDraftShim(args []string, errOut, stdout io.Writer) int {
	fs := flag.NewFlagSet("draft-shim", flag.ContinueOnError)
	fs.SetOutput(errOut)
	bundleDir := fs.String("bundle", "", "bundle directory or packed archive containing the two layers")
	fromVersion := fs.String("from", "", "the old contract version (layer subdir) to bridge from")
	toVersion := fs.String("to", "", "the new contract version (layer subdir) to bridge to")
	outFile := fs.String("out", "", "write the drafted override to this file; default stdout")
	strict := fs.Bool("strict", false, "suppress heuristic renames; surface each type-compatible non-intent removed/added pair as a candidate")
	renameConfidence := fs.Float64("rename-confidence", 1, "minimum normalized name similarity for heuristic same-type renames (0 to 1; 1 preserves exact normalized-name matching)")
	renameIntent := fs.String("rename-intent", "", "YAML file of explicit old-to-new same-type field rename mappings for this comparison")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *bundleDir == "" || *fromVersion == "" || *toVersion == "" {
		fmt.Fprintln(errOut, "usage: wavefront-bundle draft-shim --bundle <dir-or-archive> --from <version> --to <version> [--out <file>] [--strict] [--rename-confidence <0..1>] [--rename-intent <file>]")
		return 2
	}
	files, err := bundle.ReadFiles(*bundleDir,
		filepath.ToSlash(filepath.Join(*fromVersion, "openapi.json")),
		filepath.ToSlash(filepath.Join(*toVersion, "openapi.json")),
	)
	if err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle draft-shim:", err)
		return 1
	}
	fromBytes, toBytes := files[0], files[1]
	var intents []bundlegen.RenameIntent
	if *renameIntent != "" {
		intentBytes, readErr := os.ReadFile(*renameIntent)
		if readErr != nil {
			fmt.Fprintln(errOut, "wavefront-bundle draft-shim:", readErr)
			return 1
		}
		intents, err = bundlegen.LoadRenameIntents(intentBytes)
		if err != nil {
			fmt.Fprintln(errOut, "wavefront-bundle draft-shim:", err)
			return 1
		}
	}
	proposal, err := bundlegen.DraftShimWithOptions(fromBytes, toBytes, bundlegen.DraftOptions{
		RenameConfidence: *renameConfidence,
		Strict:           *strict,
		RenameIntents:    intents,
	})
	if err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle draft-shim:", err)
		return 1
	}
	rendered := proposal.RenderYAML(bundlegen.RenderOptions{})
	if *outFile != "" {
		if err := os.WriteFile(*outFile, []byte(rendered), 0o644); err != nil {
			fmt.Fprintln(errOut, "wavefront-bundle draft-shim:", err)
			return 1
		}
		return 0
	}
	if _, err := fmt.Fprint(stdout, rendered); err != nil {
		fmt.Fprintln(errOut, "wavefront-bundle draft-shim:", err)
		return 1
	}
	return 0
}
