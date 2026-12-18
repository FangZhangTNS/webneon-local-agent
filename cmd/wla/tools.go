package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"webllm-local-agent/internal/shellbridge"
)

func cmdTools(opts globalOpts, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		return &flagHelp{text: `Usage: wla tools list [--preset review] | describe NAME
       wla tools validate --file calls.json [--preset review] [--root DIR]
       wla tools call read --input-file args.json [--root DIR]
Use - for piped UTF-8 input. Validation accepts command objects, arrays or directives.
Offline call accepts a single argument object, without op, for read-only CLI tools.
`}
	}
	sub := args[0]
	fs := newFlagSet("tools " + sub)
	preset := fs.String("preset", "", "filter by ask, review, edit or shell")
	root, file := ".", ""
	switch sub {
	case "list", "describe":
	case "validate", "call":
		fs.StringVar(&root, "root", ".", "workspace directory")
		key := "file"
		if sub == "call" {
			key = "input-file"
		}
		fs.StringVar(&file, key, "", "UTF-8 JSON input file or - for stdin")
	default:
		return fmt.Errorf("unknown tools command %q", sub)
	}
	if err := parseArgs(fs, args[1:]); err != nil {
		return err
	}
	if !shellbridge.ValidPreset(*preset) {
		return fmt.Errorf("INVALID_PRESET: %q", *preset)
	}
	named := sub == "describe" || sub == "call"
	if (named && fs.NArg() != 1) || (!named && fs.NArg() != 0) {
		return fmt.Errorf("invalid tool name count; see wla tools --help")
	}
	names := shellbridge.ToolNames(*preset)
	if sub == "list" {
		printResult(opts, map[string]any{"preset": *preset, "tools": names, "count": len(names)}, func() {
			for _, name := range names {
				d, _ := shellbridge.DescribeTool(name)
				fmt.Printf("%-22s %-18s %s\n", name, strings.Join(d.Backends, ","), d.Description)
			}
		})
		return nil
	}
	d, ok := shellbridge.DescribeTool(fs.Arg(0))
	if named && (!ok || !slices.Contains(names, d.Name)) {
		return fmt.Errorf("INVALID_TOOL: tool is unavailable for the requested preset")
	}
	if sub == "describe" {
		printResult(opts, d, nil)
		return nil
	}
	if file == "" {
		return fmt.Errorf("missing input file; see wla tools --help")
	}
	var raw string
	var err error
	if file == "-" {
		if st, e := os.Stdin.Stat(); e != nil || st.Mode()&os.ModeCharDevice != 0 {
			return fmt.Errorf("expected piped input")
		}
		raw, err = readRunText(os.Stdin)
	} else {
		raw, err = readRunTextFile(file)
	}
	if err != nil {
		return fmt.Errorf("INVALID_INPUT: %w", err)
	}
	ws, err := shellbridge.NewWorkspace(root)
	if err != nil {
		return fmt.Errorf("INVALID_ROOT: %w", err)
	}
	if sub == "validate" {
		ops, err := ws.ValidateTools([]byte(raw), *preset)
		if err != nil {
			return fmt.Errorf("INVALID_BATCH: %w", err)
		}
		printResult(opts, map[string]any{"valid": true, "operations": ops, "count": len(ops)}, nil)
		return nil
	}
	if !slices.Contains(d.Backends, "cli") {
		return fmt.Errorf("INVALID_TOOL: offline calls require a read-only CLI tool")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(d.TimeoutSeconds)*time.Second)
	defer cancel()
	result, err := ws.CallTool(ctx, *preset, d.Name, []byte(raw))
	if err != nil {
		if result.Op == "" {
			return fmt.Errorf("INVALID_INPUT: %w", err)
		}
		return emitJSONErrorWithData(opts, err.Error(), result, nil)
	}
	printResult(opts, result, nil)
	return nil
}
