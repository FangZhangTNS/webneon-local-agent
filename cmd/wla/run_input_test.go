package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRunSchemaChecks(t *testing.T) {
	schema := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(schema, []byte(`{"type":"object","required":["ids","ok"],"properties":{"ids":{"type":"array","items":{"type":"integer"}},"ok":{"enum":[true]}},"additionalProperties":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	validate, _, err := loadRunSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	if err = validate(`{"ok":true,"ids":[0,1.0,9007199254740993]}`); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{`[]`, `{"ids":[1]}`, `{"ids":[1.01],"ok":true}`, `{"ids":[],"ok":false}`, `{"ids":[],"ok":true,"secret":true}`, `{} {}`, "```json\n{}\n```"} {
		if validate(text) == nil {
			t.Errorf("accepted %s", text)
		}
	}
}

func TestRunPromptSources(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	path := filepath.Join(t.TempDir(), "prompt file.md")
	const prompt = "  --json\r\n\u6d4b\u8bd5\n"
	if err := os.WriteFile(path, []byte("\uFEFF"+prompt), 0o600); err != nil {
		t.Fatal(err)
	}
	got, source, err := readRunPrompt(fs, false, path, true, true)
	if err != nil || got != prompt || source != path {
		t.Fatalf("prompt-file: %q %q %v", got, source, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	got, source, err = readRunPrompt(fs, true, "", true, true)
	if err != nil || got != prompt || source != "stdin" {
		t.Fatalf("stdin: %q %q %v", got, source, err)
	}
	if _, err = f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if err = fs.Parse([]string{"prefix"}); err != nil {
		t.Fatal(err)
	}
	got, _, err = readRunPrompt(fs, true, "", false, false)
	if err != nil || got != "prefix\n"+strings.TrimSpace(prompt) {
		t.Fatalf("legacy: %q %v", got, err)
	}
}

func TestRunPackUTF8AndRoot(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "src")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildContextPack(ws, []string{"../outside.txt"}, true); err == nil {
		t.Fatal("packed file outside workspace")
	}
	if err := os.WriteFile(filepath.Join(ws, "input.txt"), []byte(strings.Repeat("\u6d4b", maxPackSingleBytes/3+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	pack, err := buildContextPack(ws, []string{"*.txt"}, true)
	if err != nil || len(pack.paths) != 1 || !utf8.Valid(pack.data) || !strings.Contains(string(pack.data), "[truncated") {
		t.Fatalf("pack: %v len=%d", err, len(pack.data))
	}
}
