package shellbridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFinalBatchReadCursor(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&source, "%03d %s\n", i, strings.Repeat("<>\u6d4b", 11))
	}
	text := strings.TrimSuffix(source.String(), "\n")
	if err := os.WriteFile(filepath.Join(ws.Root, "a.txt"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	for _, budget := range []int{4000, MaxResultChars} {
		var joined strings.Builder
		for start := 1; start <= 220; {
			data, err := ws.readRange(t.Context(), FileRange{Path: "a.txt", StartLine: start}, MaxResultChars-512)
			if err != nil {
				t.Fatal(err)
			}
			page := OpResult{Op: "read", OK: true, Data: data}
			raw := FormatShellResults([]OpResult{page, {Op: "read_many", OK: true, Data: map[string]any{"ranges": []map[string]any{data}}}}, budget)
			var got []OpResult
			if len(raw) > budget || json.Unmarshal([]byte(strings.TrimPrefix(raw, "@@RESULT ")), &got) != nil || len(got) != 2 || !got[0].OK || !got[1].OK {
				t.Fatal(raw)
			}
			for i, p := range []map[string]any{got[0].Data, got[1].Data["ranges"].([]any)[0].(map[string]any)} {
				part := p["content"].(string)
				if i == 0 {
					joined.WriteString(part)
				}
				if p["truncated"] == true {
					next := int(p["startLine"].(float64)) + strings.Count(part, "\n")
					if !strings.HasSuffix(part, "\n") || p["nextLine"] != float64(next) || p["endLine"] != float64(next-1) {
						t.Fatal(p)
					}
				}
			}
			if got[0].Data["truncated"] != true {
				break
			}
			start = int(got[0].Data["nextLine"].(float64))
		}
		if joined.String() != text {
			t.Fatal("read lost or repeated lines")
		}
	}
}

func TestLongLineCursorAcrossReadAndReadMany(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := "intro\r\n" + strings.Repeat("\u4e2d\U0001f600<&\"", 4100) + "\r\ntail"
	if err := os.WriteFile(filepath.Join(ws.Root, "test.txt"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"read", "read_many"} {
		for _, budget := range []int{MaxResultChars, 4000} {
			var joined strings.Builder
			line, offset := 1, 0
			for page := 0; ; page++ {
				if page > 100 {
					t.Fatal("cursor stalled")
				}
				f := FileRange{Path: "test.txt", StartLine: line, Offset: offset}
				args, _ := json.Marshal(f)
				if op == "read_many" {
					args, _ = json.Marshal(map[string]any{"files": []FileRange{f}})
				}
				r, err := ws.CallTool(t.Context(), "review", op, args)
				if err != nil {
					t.Fatal(err)
				}
				raw := FormatResults([]OpResult{r}, budget)
				var result OpResult
				if len(raw) > budget || json.Unmarshal([]byte(strings.TrimPrefix(raw, "@@RESULT ")), &result) != nil || !result.OK {
					t.Fatal(raw)
				}
				d := result.Data
				if op == "read_many" {
					d = d["ranges"].([]any)[0].(map[string]any)
				}
				part := d["content"].(string)
				joined.WriteString(part)
				if d["truncated"] != true {
					break
				}
				next := int(d["nextLine"].(float64))
				if next == line {
					if d["partialLine"] != true || len(part) == 0 || d["nextOffset"] != float64(offset+len(part)) {
						t.Fatal("invalid partial line", d)
					}
					offset += len(part)
				} else {
					if next <= line || d["nextOffset"] != nil {
						t.Fatal("invalid next line", d)
					}
					line, offset = next, 0
				}
			}
			if joined.String() != source {
				t.Fatal(op, budget, "lost or repeated bytes")
			}
		}
	}
	for _, args := range []string{`{"path":"test.txt","startLine":2,"offset":1}`, `{"path":"test.txt","offset":7}`, `{"path":"test.txt","offset":-1}`} {
		if _, err := ws.CallTool(t.Context(), "review", "read", []byte(args)); err == nil {
			t.Fatal(args)
		}
	}
}

func TestSearchWindowsLinesAndEmptyReadSchema(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"empty.txt": "", "windows.txt": "before\r\nmatch\r\nafter"} {
		if err := os.WriteFile(filepath.Join(ws.Root, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := ws.CallTool(t.Context(), "review", "search", []byte(`{"pattern":"^match$","contextLines":1}`))
	if err != nil {
		t.Fatal(err)
	}
	hits := r.Data["hits"].([]map[string]any)
	if len(hits) != 1 || hits[0]["line"] != 2 || hits[0]["text"] != "match" || fmt.Sprint(hits[0]["context"]) != "[before match after]" {
		t.Fatal(hits)
	}
	r, err = ws.CallTool(t.Context(), "review", "read", []byte(`{"path":"empty.txt"}`))
	d, _ := DescribeTool("read")
	if err != nil || r.Data["endLine"] != 0 || r.Data["truncated"] != false || d.OutputSchema["properties"].(schema)["endLine"].(schema)["minimum"] != 0 {
		t.Fatal(r, err)
	}
	if _, err := ws.CallTool(t.Context(), "review", "read", []byte(`{"path":"empty.txt","endLine":0}`)); err == nil {
		t.Fatal("input must remain one-based")
	}
}

func TestFinalBatchCannotFitOneRecord(t *testing.T) {
	text := strings.Repeat("x", 3000)
	data := map[string]any{"content": text, "startLine": 25, "endLine": 25, "truncated": true, "nextLine": 26}
	r := OpResult{OK: true, Op: "read", Data: data}
	raw := FormatResults([]OpResult{r, r}, 4000)
	var got []OpResult
	if json.Unmarshal([]byte(strings.TrimPrefix(raw, "@@RESULT ")), &got) != nil || len(got) != 2 || got[0].OK || got[0].ErrorCode != "RESULT_TRUNCATED" || got[0].Data["nextLine"] != nil || data["content"] != text {
		t.Fatal(raw)
	}
}

func TestFinalBatchOffsetCursor(t *testing.T) {
	for _, key := range []string{"entries", "hits", "matches"} {
		var items []map[string]any
		var names []any
		for i := 0; i < 200; i++ {
			name := fmt.Sprintf("%d-%s", i, strings.Repeat("x", 100))
			items = append(items, map[string]any{"name": name})
			names = append(names, name)
		}
		for offset := 0; offset < len(items); {
			data := pageResult(".", key, items[offset:], offset, false)
			if key == "matches" {
				data = pageResult(".", key, names[offset:], offset, false)
			}
			r := OpResult{OK: true, Op: map[string]string{"entries": "list", "hits": "search", "matches": "glob"}[key], Data: data}
			raw := FormatResults([]OpResult{r, r}, 4000)
			var got []OpResult
			if len(raw) > 4000 || json.Unmarshal([]byte(strings.TrimPrefix(raw, "@@RESULT ")), &got) != nil || !got[0].OK {
				t.Fatal(raw)
			}
			page := got[0].Data
			values := page[key].([]any)
			if len(values) == 0 {
				t.Fatal("no progress")
			}
			for _, v := range values {
				if key != "matches" {
					v = v.(map[string]any)["name"]
				}
				if v != names[offset] {
					t.Fatal(v, offset)
				}
				offset++
			}
			if offset < len(items) && (page["truncated"] != true || page["nextOffset"] != float64(offset)) {
				t.Fatal("cursor skipped records", page)
			}
		}
	}
}

func TestShellArtifactPathAndTurnDefaults(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	sh, err := NewShellSession(outside)
	if err != nil {
		t.Fatal(err)
	}
	sh.configureTurn(time.Second, time.Second, true, ws.Root)
	if sh.CWD() != ws.Root || sh.restrictRoot != ws.Root {
		t.Fatal("stale cwd")
	}
	sh.configureTurn(0, 0, false, ws.Root)
	if sh.timeout != DefaultShellTimeout || sh.idleTimeout != 0 || sh.restrictRoot != "" {
		t.Fatal("stale turn options")
	}
	r := NewRunner(&mockExt{}, ws, RoomHooks{})
	for _, root := range []string{ws.Root, outside} {
		p := filepath.Join(root, "saved", "file.txt")
		out, err := r.opSaveFromSandbox(t.Context(), "test", "ssh", sh, p, "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		path := out["destPath"].(string)
		if root == ws.Root && path != "saved/file.txt" || root == outside && filepath.IsLocal(path) {
			t.Fatal(path)
		}
	}
}
