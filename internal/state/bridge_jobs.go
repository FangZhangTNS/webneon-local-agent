package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	ErrJobExpired        = errors.New("job data expired")
	ErrJobConflict       = errors.New("job state changed")
	ErrOperationConflict = errors.New("operation already started or receipt does not match")
)

// The original meta_kv receipt is retained for older binaries. A missing snapshot
// for such a receipt is never evidence that dispatch did not occur.
func (s *SQLiteStore) InitBridgeJobs() error {
	if s == nil {
		return errSQLiteClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSQLiteClosed
	}
	const migration = "bridge_jobs_v1"
	done, err := s.hasMigrationLocked(migration)
	if err != nil {
		return err
	}
	if !done {
		var populated bool
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM meta_kv) OR EXISTS(SELECT 1 FROM direct_threads)
			OR EXISTS(SELECT 1 FROM direct_archives) OR EXISTS(SELECT 1 FROM webllm_sessions) OR EXISTS(SELECT 1 FROM projects)`).Scan(&populated); err != nil {
			return err
		}
		if populated {
			// VACUUM INTO includes committed WAL pages, unlike a filesystem copy of wla.db.
			if _, err := s.db.Exec(`VACUUM INTO ?`, fmt.Sprintf("%s.before-bridge-jobs-%d.bak", s.path, time.Now().UnixNano())); err != nil {
				return fmt.Errorf("back up job database: %w", err)
			}
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS bridge_jobs (
			id TEXT PRIMARY KEY, request_key TEXT UNIQUE, digest TEXT NOT NULL,
			budget_ms INTEGER NOT NULL, deadline_ms INTEGER NOT NULL,
			status TEXT NOT NULL, last_seq INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
			snapshot TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS bridge_job_status ON bridge_jobs(status)`,
		`CREATE INDEX IF NOT EXISTS bridge_job_expiry ON bridge_jobs(expires_ms) WHERE expires_ms>0`,
		`CREATE TABLE IF NOT EXISTS bridge_job_events (
			job_id TEXT NOT NULL REFERENCES bridge_jobs(id), seq INTEGER NOT NULL,
			time TEXT NOT NULL, type TEXT NOT NULL, data TEXT NOT NULL,
			log_seq INTEGER, step_no INTEGER, step_json TEXT,
			PRIMARY KEY(job_id,seq), UNIQUE(job_id,log_seq), UNIQUE(job_id,step_no))`,
		`CREATE TABLE IF NOT EXISTS bridge_job_operations (
			job_id TEXT NOT NULL REFERENCES bridge_jobs(id), turn INTEGER NOT NULL, op_index INTEGER NOT NULL,
			op TEXT NOT NULL, digest TEXT NOT NULL, status TEXT NOT NULL,
			started_at TEXT NOT NULL, finished_at TEXT, PRIMARY KEY(job_id,turn,op_index))`,
	} {
		if _, err := tx.Exec(ddl); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(name,applied_at) VALUES(?,?)`, migration, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

type BridgeJobEvent struct {
	JobID string          `json:"jobId"`
	Seq   int             `json:"seq"`
	Time  string          `json:"time"`
	Type  string          `json:"type"`
	Data  json.RawMessage `json:"data"`
}

type BridgeOperation struct {
	Turn   int    `json:"turn"`
	Index  int    `json:"index"`
	Op     string `json:"op"`
	Digest string `json:"digest"`
	Status string `json:"status"`
}

type BridgeJobChange struct {
	BridgeJobEvent
	Status         string
	Snapshot       json.RawMessage
	ExpiresMs      int64
	LogSeq, StepNo int
	Step           json.RawMessage
	Operation      *BridgeOperation
}

type BridgeJobReceipt struct {
	Key, Digest          string
	BudgetMs, DeadlineMs int64
}

func (s *SQLiteStore) BridgeReceipt(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errSQLiteClosed
	}
	var value string
	err := s.db.QueryRow(`SELECT value FROM meta_kv WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		// Also honor the unique key in the jobs table after a metadata rollback.
		err = s.db.QueryRow(`SELECT id||':'||digest FROM bridge_jobs WHERE request_key=?`, key).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
	}
	return value, err
}

// SaveBridgeJob commits the receipt, next contiguous event, operation boundary
// and matching snapshot together. Only the first event may create a job.
func (s *SQLiteStore) SaveBridgeJob(ctx context.Context, c BridgeJobChange, claim *BridgeJobReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSQLiteClosed
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if claim != nil {
		if c.Seq != 1 || c.Status != "running" || c.JobID == "" {
			return ErrJobConflict
		}
		if claim.Key != "" {
			result, err := tx.Exec(`INSERT INTO meta_kv(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, claim.Key, c.JobID+":"+claim.Digest)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return ErrJobConflict
			}
		}
		_, err = tx.Exec(`INSERT INTO bridge_jobs(id,request_key,digest,budget_ms,deadline_ms,status,last_seq,expires_ms,snapshot)
			VALUES(?,NULLIF(?,''),?,?,?,'running',0,0,'')`, c.JobID, claim.Key, claim.Digest, claim.BudgetMs, claim.DeadlineMs)
		if err != nil {
			return err
		}
	}
	result, err := tx.Exec(`UPDATE bridge_jobs SET last_seq=last_seq+1,status=?,expires_ms=?,snapshot=?
		WHERE id=? AND status='running' AND last_seq=?`, c.Status, c.ExpiresMs, string(c.Snapshot), c.JobID, c.Seq-1)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrJobConflict
	}
	if op := c.Operation; op != nil {
		switch op.Status {
		case "started":
			result, err = tx.Exec(`INSERT INTO bridge_job_operations(job_id,turn,op_index,op,digest,status,started_at)
				VALUES(?,?,?,?,?,'started',?) ON CONFLICT DO NOTHING`, c.JobID, op.Turn, op.Index, op.Op, op.Digest, c.Time)
		case "completed", "failed", "unknown":
			result, err = tx.Exec(`UPDATE bridge_job_operations SET status=?,finished_at=?
				WHERE job_id=? AND turn=? AND op_index=? AND op=? AND digest=? AND status='started'`, op.Status, c.Time, c.JobID, op.Turn, op.Index, op.Op, op.Digest)
		default:
			return ErrOperationConflict
		}
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrOperationConflict
		}
	}
	_, err = tx.Exec(`INSERT INTO bridge_job_events(job_id,seq,time,type,data,log_seq,step_no,step_json)
		VALUES(?,?,?,?,?,NULLIF(?,0),NULLIF(?,0),NULLIF(?,''))`, c.JobID, c.Seq, c.Time, c.Type, string(c.Data), c.LogSeq, c.StepNo, string(c.Step))
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) BridgeJob(id string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw []byte
	var status string
	if err := s.db.QueryRow(`SELECT status,snapshot FROM bridge_jobs WHERE id=?`, id).Scan(&status, &raw); err != nil {
		return nil, err
	}
	if status == "expired" {
		return nil, ErrJobExpired
	}
	return raw, nil
}

func (s *SQLiteStore) BridgeJobSnapshots(status string, limit int) ([]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT snapshot FROM bridge_jobs WHERE status<>'expired' AND (?='' OR status=?) ORDER BY rowid DESC LIMIT ?`, status, status, limit)
	if err != nil {
		return nil, err
	}
	return scanBridgeJSON(rows)
}

func scanBridgeJSON(rows *sql.Rows) ([]json.RawMessage, error) {
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) BridgeJobSteps(id string, start, end int) ([]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT step_json FROM bridge_job_events WHERE job_id=? AND step_no BETWEEN ? AND ? ORDER BY step_no`, id, start+1, end+1)
	if err != nil {
		return nil, err
	}
	return scanBridgeJSON(rows)
}

func (s *SQLiteStore) BridgeJobLogs(id string, since int) ([]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT data FROM bridge_job_events WHERE job_id=? AND log_seq>? ORDER BY log_seq`, id, since)
	if err != nil {
		return nil, err
	}
	return scanBridgeJSON(rows)
}

func (s *SQLiteStore) BridgeJobEvents(id string, since, limit int) ([]BridgeJobEvent, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest int
	if err := s.db.QueryRow(`SELECT COALESCE(MIN(seq),0) FROM bridge_job_events WHERE job_id=?`, id).Scan(&earliest); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT seq,time,type,data FROM bridge_job_events WHERE job_id=? AND seq>? ORDER BY seq LIMIT ?`, id, since, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]BridgeJobEvent, 0)
	for rows.Next() {
		e := BridgeJobEvent{JobID: id}
		var raw []byte
		if err := rows.Scan(&e.Seq, &e.Time, &e.Type, &raw); err != nil {
			return nil, 0, err
		}
		e.Data = raw
		out = append(out, e)
	}
	return out, earliest, rows.Err()
}

func (s *SQLiteStore) PendingBridgeOperations(id string) ([]BridgeOperation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT turn,op_index,op,digest,status FROM bridge_job_operations WHERE job_id=? AND status='started' ORDER BY turn,op_index`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BridgeOperation
	for rows.Next() {
		var op BridgeOperation
		if err := rows.Scan(&op.Turn, &op.Index, &op.Op, &op.Digest, &op.Status); err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// Pruning deliberately leaves the request key, digest and job ID tombstone.
func (s *SQLiteStore) ExpireBridgeJobs(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const due = `SELECT id FROM bridge_jobs WHERE expires_ms>0 AND expires_ms<=? AND status<>'running'`
	for _, stmt := range []string{
		`DELETE FROM bridge_job_events WHERE job_id IN (` + due + `)`,
		`DELETE FROM bridge_job_operations WHERE job_id IN (` + due + `)`,
		`UPDATE bridge_jobs SET status='expired',expires_ms=0,snapshot='' WHERE id IN (` + due + `)`,
	} {
		if _, err := tx.Exec(stmt, now.UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
