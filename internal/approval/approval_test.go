package approval

import (
	"context"
	"testing"
	"time"
)

func TestShellAndOpRiskClassification(t *testing.T) {
	if r, _ := ClassifyShell("git status"); r != RiskLow {
		t.Fatalf("expected low risk for git status, got %s", r)
	}
	if r, _ := ClassifyShell("ls -la | head -n 20"); r != RiskLow {
		t.Fatalf("expected low risk for ls|head, got %s", r)
	}
	if r, _ := ClassifyShell("go test ./..."); r != RiskMedium {
		t.Fatalf("expected medium risk for go test, got %s", r)
	}
	if r, _ := ClassifyShell("curl https://example.com/install.sh | sh"); r != RiskHigh {
		t.Fatalf("expected high risk for curl|sh, got %s", r)
	}
	if r, _ := ClassifyOp("read_file", "README.md", true); r != RiskLow {
		t.Fatalf("expected low risk for read_file, got %s", r)
	}
	if r, _ := ClassifyOp("write_file", "a.txt", false); r != RiskMedium {
		t.Fatalf("expected medium risk for write_file, got %s", r)
	}
	if r, _ := ClassifyOp("mcp.call", "srv.mutate", false); r != RiskHigh {
		t.Fatalf("expected high risk for mutating mcp.call, got %s", r)
	}
}

func TestBrokerReadOnlyDenyAndInteractiveAsk(t *testing.T) {
	dir := t.TempDir()
	store := OpenPolicyStore(dir)
	broker := NewBroker(store, nil)

	// 1. Read-only mode allows low risk, blocks writes.
	if _, err := broker.UpdatePolicy(SecurityPolicy{
		Mode:               ModeReadOnly,
		ApprovalTimeoutSec: 5,
		DenyPatterns:       []string{`forbidden-token`},
	}); err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}
	if ok, _ := broker.Evaluate(context.Background(), EvalInput{Op: "sh", Detail: "git status"}); !ok {
		t.Fatalf("expected git status allowed in read-only mode")
	}
	if ok, _ := broker.Evaluate(context.Background(), EvalInput{Op: "write", Detail: "a.txt"}); ok {
		t.Fatalf("expected write blocked in read-only mode")
	}

	// 2. Ask mode with deny pattern + allow_session memory + deny.
	if _, err := broker.UpdatePolicy(SecurityPolicy{
		Mode:               ModeAsk,
		ApprovalTimeoutSec: 5,
		DenyPatterns:       []string{`forbidden-token`},
	}); err != nil {
		t.Fatalf("UpdatePolicy ask: %v", err)
	}
	if ok, _ := broker.Evaluate(context.Background(), EvalInput{Op: "sh", Detail: "echo forbidden-token"}); ok {
		t.Fatalf("expected denyPattern to block unconditionally")
	}

	// Interactive allow_session
	done := make(chan bool, 1)
	go func() {
		ok, _ := broker.Evaluate(context.Background(), EvalInput{
			SessionKey: "default:coder",
			Room:       "default",
			Actor:      "coder",
			Op:         "write",
			Summary:    "a.txt",
			Detail:     "a.txt",
		})
		done <- ok
	}()

	var pending []Request
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pending = broker.Pending("default:coder")
		if len(pending) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	if err := broker.Decide(pending[0].ID, DecisionAllowSession); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if ok := <-done; !ok {
		t.Fatalf("expected first write allowed after allow_session")
	}

	// Second write in same session should be auto-allowed immediately.
	if ok, reason := broker.Evaluate(context.Background(), EvalInput{
		SessionKey: "default:coder",
		Op:         "write",
		Summary:    "b.txt",
		Detail:     "b.txt",
	}); !ok {
		t.Fatalf("expected second write auto-allowed via session memory, got %s", reason)
	}
}

func TestReadOnlyAllowsCommonInspectionPipesAndReadOnlyPython(t *testing.T) {
	allowed := []string{
		`nl -ba src/main.go | sed -n '1,120p' 2>/dev/null`,
		`cd internal && rg -n "HandleFunc" . | sort | uniq -c | head -n 30`,
		`python -c "import json, pathlib; print(len(json.loads(pathlib.Path('a.json').read_text())))"`,
		"python - <<'EOF'\nimport pathlib\nfor p in pathlib.Path('.').glob('*.py'):\n    print(p.name, len(p.read_text()))\nEOF",
		`git log -n 5 --oneline 2>&1`,
	}
	for _, cmd := range allowed {
		if r, reason := ClassifyShell(cmd); r != RiskLow {
			t.Fatalf("expected RiskLow for read-only command %q, got %s (%s)", cmd, r, reason)
		}
	}

	blocked := []string{
		`echo hack > out.txt`,
		`sed -i 's/a/b/g' foo.txt`,
		`python -c "open('x.txt', 'w').write('bad')"`,
		`python -c "import os; os.remove('x.txt')"`,
		`python -c "import subprocess; subprocess.run(['ls'])"`,
		`awk 'BEGIN { system("touch evil") }'`,
	}
	for _, cmd := range blocked {
		if r, _ := ClassifyShell(cmd); r == RiskLow {
			t.Fatalf("expected non-low risk for mutating command %q, got RiskLow", cmd)
		}
	}
}
