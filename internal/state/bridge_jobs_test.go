package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestBridgeMigrationBacksUpCommittedWALAndRetainsLegacyReceipt(t *testing.T) {
	s, err := OpenSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.db.SetMaxIdleConns(1)
	const key, value = "bridge.request.before", "job-old:legacy-digest"
	if err := s.SetMeta(key, value); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.InitBridgeJobs(); err != nil {
			t.Fatal(err)
		}
	}
	backups, err := filepath.Glob(s.Path() + ".before-bridge-jobs-*.bak")
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups=%v err=%v", backups, err)
	}
	backup, err := sql.Open("sqlite", backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var saved string
	if err := backup.QueryRow(`SELECT value FROM meta_kv WHERE key=?`, key).Scan(&saved); err != nil || saved != value {
		t.Fatalf("backup receipt=%s err=%v", saved, err)
	}
	if v, err := s.BridgeReceipt(key); err != nil || v != value {
		t.Fatalf("receipt=%s err=%v", v, err)
	}
	if _, err := s.BridgeJob("job-old"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("legacy job reconstructed without evidence: %v", err)
	}
}

func TestBridgeJournalRollsBackReceiptAndOperationOnEventFailure(t *testing.T) {
	s, err := OpenSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.InitBridgeJobs(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER inject_failure BEFORE INSERT ON bridge_job_events WHEN NEW.type='fail' BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	claim := &BridgeJobReceipt{Key: "bridge.request.x", Digest: "original"}
	change := BridgeJobChange{BridgeJobEvent: BridgeJobEvent{JobID: "job-tx", Seq: 1, Time: "t", Type: "fail", Data: json.RawMessage(`{}`)}, Status: "running", Snapshot: json.RawMessage(`{"lastSeq":1}`)}
	if err := s.SaveBridgeJob(ctx, change, claim); err == nil {
		t.Fatal("missing admission failure")
	}
	if v, err := s.BridgeReceipt(claim.Key); v != "" || err != nil {
		t.Fatalf("partial receipt %q err=%v", v, err)
	}
	change.Type = "accepted"
	if err := s.SaveBridgeJob(ctx, change, claim); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBridgeJob(ctx, change, claim); !errors.Is(err, ErrJobConflict) {
		t.Fatal("duplicate admission", err)
	}
	change.Seq, change.Type = 2, "fail"
	change.Snapshot = json.RawMessage(`{"lastSeq":2}`)
	change.Operation = &BridgeOperation{Turn: 1, Index: 1, Op: "write", Digest: "abcdef", Status: "started"}
	if err := s.SaveBridgeJob(ctx, change, nil); err == nil {
		t.Fatal("operation advanced without event")
	}
	if ops, err := s.PendingBridgeOperations(change.JobID); err != nil || len(ops) != 0 {
		t.Fatal(ops, err)
	}
	if raw, err := s.BridgeJob(change.JobID); err != nil || string(raw) != `{"lastSeq":1}` {
		t.Fatalf("snapshot %s err=%v", raw, err)
	}
	change.Type = "operation"
	if err := s.SaveBridgeJob(ctx, change, nil); err != nil {
		t.Fatal(err)
	}
	change.Seq = 3
	change.Operation.Status = "completed"
	change.Operation.Digest = "replacement"
	if err := s.SaveBridgeJob(ctx, change, nil); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("accepted mismatched receipt", err)
	}
	change.Operation.Digest = "abcdef"
	if err := s.SaveBridgeJob(ctx, change, nil); err != nil {
		t.Fatal(err)
	}
	change.Seq, change.Type, change.Operation, change.Status = 4, "terminal", nil, "completed"
	change.ExpiresMs = time.Now().UnixMilli()
	if err := s.SaveBridgeJob(ctx, change, nil); err != nil {
		t.Fatal(err)
	}
	change.Seq = 5
	if err := s.SaveBridgeJob(ctx, change, nil); !errors.Is(err, ErrJobConflict) {
		t.Fatal("overwrote terminal state", err)
	}
	if err := s.ExpireBridgeJobs(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BridgeJob(change.JobID); !errors.Is(err, ErrJobExpired) {
		t.Fatal(err)
	}
	for _, table := range []string{"bridge_job_operations", "bridge_job_events"} {
		var n int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s retained %d rows: %v", table, n, err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM meta_kv WHERE key=?`, claim.Key); err != nil {
		t.Fatal(err)
	}
	if got, err := s.BridgeReceipt(claim.Key); err != nil || got != "job-tx:original" {
		t.Fatal("tombstone lost", got, err)
	}
}
