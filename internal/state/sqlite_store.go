package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"webllm-local-agent/internal/protocol"
)

const (
	sqliteDBFilename              = "wla.db"
	migrationLegacyDirectThreads  = "legacy_direct_threads"
	migrationLegacyDirectArchives = "legacy_direct_archives"
	migrationLegacyWebLLMSessions = "legacy_webllm_sessions"
	maxNonASCIISearchScan         = 5000
)

var errSQLiteClosed = errors.New("SQLITE_CLOSED: database handle is closed")

// SQLiteLoadedThread represents one direct thread hydrated from SQLite on startup,
// keeping a bounded in-memory hot window while retaining full lossless counts/history on disk.
type SQLiteLoadedThread struct {
	Session       protocol.DirectSession
	HotMessages   []protocol.DirectMessage
	TotalMessages int
	MaxSeq        int
	UnreadCount   int
	EvictedChars  int
	EvictedTokens int
}

// SQLiteDirectSearchRow is a single matching active direct message returned by SQLite search.
type SQLiteDirectSearchRow struct {
	Session protocol.DirectSession
	Message protocol.DirectMessage
}

// SQLiteArchiveRecord is a single direct archive row returned by SQLite queries.
type SQLiteArchiveRecord struct {
	Entry    protocol.DirectArchiveEntry
	Session  protocol.DirectSession
	Messages []protocol.DirectMessage
}

type sqliteArchiveMeta struct {
	Entry   protocol.DirectArchiveEntry `json:"entry"`
	Session protocol.DirectSession      `json:"session"`
}

// SQLiteStore is the pure-Go (zero CGO) SQLite WAL single-source-of-truth store
// backing DirectChatManager threads, messages, project archives, and WebLLMDB sessions.
type SQLiteStore struct {
	mu      sync.Mutex
	path    string
	dataDir string
	db      *sql.DB
	closed  bool
}

// OpenSQLiteStore opens or creates <dataDir>/webllm-local-agent.db in WAL mode,
// applies idempotent DDL, and runs one-time lossless cold migration from legacy
// direct/*.json and direct-archives/*/*.json files when the corresponding tables are empty.
func OpenSQLiteStore(dataDir string) (*SQLiteStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = ResolveConfigDir()
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("SQLITE_MKDIR_FAILED: %w", err)
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		absDir = dataDir
	}
	dbPath := filepath.Join(absDir, sqliteDBFilename)
	slashPath := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("SQLITE_OPEN_FAILED: %w", err)
	}
	db.SetMaxOpenConns(1)
	if testing.Testing() {
		// Release Windows file handles immediately after each operation in tests so
		// t.TempDir() cleanup never hits ERROR_SHARING_VIOLATION even if a test omits Close().
		db.SetMaxIdleConns(0)
	} else {
		db.SetMaxIdleConns(1)
	}

	s := &SQLiteStore{
		path:    dbPath,
		dataDir: absDir,
		db:      db,
	}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateLegacyIfNeeded(); err != nil {
		slog.Warn("sqlite legacy migration warning", "path", dbPath, "err", err)
	}
	return s, nil
}

// Path returns the absolute path to webllm-local-agent.db.
func (s *SQLiteStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func (s *SQLiteStore) CheckReady(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	return s.db.PingContext(ctx)
}

// ClaimMeta uses the same WAL connection and busy timeout as the rest of the store.
func (s *SQLiteStore) ClaimMeta(ctx context.Context, key, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return false, errSQLiteClosed
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO meta_kv(key,value) VALUES (?,?) ON CONFLICT(key) DO NOTHING`, key, value)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// A status query after restart must distinguish a lost receipt from an unknown ID.
func (s *SQLiteStore) HasBridgeReceipt(ctx context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return false, errSQLiteClosed
	}
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta_kv WHERE key GLOB 'bridge.request.*' AND substr(value,1,length(?)+1)=?||':')`, id, id).Scan(&found)
	return found, err
}

// Close gracefully closes the underlying SQLite database handle.
func (s *SQLiteStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	s.closed = true
	return s.db.Close()
}

func (s *SQLiteStore) initSchema() error {
	pragmas := []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA synchronous=NORMAL;`,
		`PRAGMA foreign_keys=ON;`,
		`PRAGMA busy_timeout=5000;`,
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("SQLITE_PRAGMA_FAILED (%s): %w", p, err)
		}
	}

	ddl := []string{
		`CREATE TABLE IF NOT EXISTS direct_threads (
			session_key TEXT PRIMARY KEY,
			room TEXT NOT NULL DEFAULT '',
			actor TEXT NOT NULL DEFAULT '',
			rev INTEGER NOT NULL DEFAULT 1,
			payload_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS direct_messages (
			id TEXT PRIMARY KEY,
			session_key TEXT NOT NULL REFERENCES direct_threads(session_key) ON DELETE CASCADE,
			seq INTEGER NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			retracted INTEGER NOT NULL DEFAULT 0,
			payload_json TEXT NOT NULL,
			timestamp TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_direct_messages_session_seq ON direct_messages(session_key, seq);`,
		`CREATE INDEX IF NOT EXISTS idx_direct_messages_retracted_ts ON direct_messages(retracted, timestamp);`,
		`CREATE TABLE IF NOT EXISTS direct_archives (
			id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			room TEXT NOT NULL,
			actor TEXT NOT NULL,
			archived_at TEXT NOT NULL,
			meta_json TEXT NOT NULL,
			messages_json TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_direct_archives_project_at ON direct_archives(project, archived_at DESC);`,
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			name TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS webllm_sessions (
			session_key TEXT PRIMARY KEY,
			room TEXT NOT NULL DEFAULT '',
			actor TEXT NOT NULL DEFAULT '',
			record_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS projects (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			path TEXT NOT NULL UNIQUE,
			default_mode TEXT NOT NULL DEFAULT 'ssh',
			description TEXT NOT NULL DEFAULT '',
			pinned INTEGER NOT NULL DEFAULT 0,
			last_opened_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS meta_kv (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
	}
	for _, stmt := range ddl {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("SQLITE_DDL_FAILED: %w", err)
		}
	}
	return nil
}

func (s *SQLiteStore) hasMigrationLocked(name string) (bool, error) {
	var marker int
	err := s.db.QueryRow(`SELECT 1 FROM schema_migrations WHERE name = ? LIMIT 1`, name).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLiteStore) migrateLegacyIfNeeded() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}

	threadsDone, err := s.hasMigrationLocked(migrationLegacyDirectThreads)
	if err != nil {
		return err
	}
	archivesDone, err := s.hasMigrationLocked(migrationLegacyDirectArchives)
	if err != nil {
		return err
	}
	wgDone, err := s.hasMigrationLocked(migrationLegacyWebLLMSessions)
	if err != nil {
		return err
	}
	if threadsDone && archivesDone && wgDone {
		return nil
	}

	directDir := filepath.Join(s.dataDir, "direct")
	archiveDir := filepath.Join(s.dataDir, "direct-archives")
	wgDir := filepath.Join(s.dataDir, "webllm-db")

	var markersToApply []string

	var legacyThreads []persistedDirectThread
	if !threadsDone {
		markersToApply = append(markersToApply, migrationLegacyDirectThreads)
		var threadCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM direct_threads`).Scan(&threadCount); err != nil {
			return err
		}
		if threadCount == 0 {
			if entries, err := os.ReadDir(directDir); err == nil {
				for _, entry := range entries {
					if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
						continue
					}
					fullPath := filepath.Join(directDir, entry.Name())
					disk, ok := readDirectThreadFile(fullPath)
					if !ok {
						disk, ok = readDirectThreadFile(fullPath + ".bak")
						if !ok {
							continue
						}
					}
					legacyThreads = append(legacyThreads, disk)
				}
			}
		}
	}

	var legacyArchives []persistedDirectArchive
	if !archivesDone {
		markersToApply = append(markersToApply, migrationLegacyDirectArchives)
		var archiveCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM direct_archives`).Scan(&archiveCount); err != nil {
			return err
		}
		if archiveCount == 0 {
			if projDirs, err := os.ReadDir(archiveDir); err == nil {
				for _, pd := range projDirs {
					if !pd.IsDir() {
						continue
					}
					slug := pd.Name()
					files, err := os.ReadDir(filepath.Join(archiveDir, slug))
					if err != nil {
						continue
					}
					for _, f := range files {
						if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".json") {
							continue
						}
						fullPath := filepath.Join(archiveDir, slug, f.Name())
						raw, readErr := os.ReadFile(fullPath)
						if readErr != nil {
							continue
						}
						var bundle persistedDirectArchive
						if json.Unmarshal(raw, &bundle) != nil || strings.TrimSpace(bundle.Entry.ID) == "" {
							continue
						}
						bundle.Entry.Path = fullPath
						if bundle.Entry.Project == "" {
							bundle.Entry.Project = slug
						}
						legacyArchives = append(legacyArchives, bundle)
					}
				}
			}
		}
	}

	var legacyWGSessions []*WebLLMSessionRecord
	if !wgDone {
		markersToApply = append(markersToApply, migrationLegacyWebLLMSessions)
		var wgCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM webllm_sessions`).Scan(&wgCount); err != nil {
			return err
		}
		if wgCount == 0 {
			if entries, err := os.ReadDir(wgDir); err == nil {
				for _, entry := range entries {
					if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
						continue
					}
					fullPath := filepath.Join(wgDir, entry.Name())
					rec, rErr := readAndVerifyRecord(fullPath)
					if rErr != nil {
						rec, rErr = readAndVerifyRecord(fullPath + ".bak")
						if rErr != nil {
							continue
						}
					}
					legacyWGSessions = append(legacyWGSessions, rec)
				}
			}
		}
	}

	if len(markersToApply) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	seenMsgIDs := make(map[string]bool)
	for _, disk := range legacyThreads {
		key := DirectKey(disk.Session.Room, disk.Session.Actor)
		sess := disk.Session
		sess.Key = key
		sess.Running = false
		sess.Compacting = false
		if sess.Rev < 1 {
			sess.Rev = 1
		}
		sess.MessageCount = len(disk.Messages)
		sess.UnreadCount = computeUnreadCount(disk.Messages, sess.LastReadSeq)
		if sess.UpdatedAt == "" {
			sess.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		}
		if err = upsertThreadTx(tx, sess); err != nil {
			return err
		}
		for idx, msg := range disk.Messages {
			if msg.Seq <= 0 {
				msg.Seq = idx + 1
			}
			msgID := strings.TrimSpace(msg.ID)
			if msgID == "" || seenMsgIDs[msgID] {
				msgID = fmt.Sprintf("mig-%s-%d-%d", sanitizeDirectFilename(key), msg.Seq, idx)
				msg.ID = msgID
			}
			seenMsgIDs[msgID] = true
			if err = upsertMessageTx(tx, key, msg); err != nil {
				return err
			}
		}
	}

	for _, bundle := range legacyArchives {
		if err = upsertArchiveTx(tx, bundle.Entry, bundle.Session, bundle.Messages); err != nil {
			return err
		}
	}

	for _, rec := range legacyWGSessions {
		if rec == nil || strings.TrimSpace(rec.SessionID) == "" {
			continue
		}
		raw, mErr := json.Marshal(rec)
		if mErr != nil {
			continue
		}
		updatedAt := strings.TrimSpace(rec.UpdatedAt)
		if updatedAt == "" {
			updatedAt = time.Now().UTC().Format(time.RFC3339)
		}
		if err = upsertWebLLMSessionTx(tx, rec.SessionID, rec.Room, rec.Actor, raw, updatedAt); err != nil {
			return err
		}
	}

	appliedAt := time.Now().UTC().Format(time.RFC3339)
	for _, name := range markersToApply {
		if _, err = tx.Exec(
			`INSERT OR IGNORE INTO schema_migrations(name, applied_at) VALUES(?, ?)`,
			name, appliedAt,
		); err != nil {
			return err
		}
	}

	err = tx.Commit()
	return err
}

func upsertThreadTx(tx *sql.Tx, sess protocol.DirectSession) error {
	clean := sess
	clean.Running = false
	clean.Compacting = false
	if clean.Rev < 1 {
		clean.Rev = 1
	}
	if clean.UpdatedAt == "" {
		clean.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`INSERT INTO direct_threads(session_key, room, actor, rev, payload_json, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(session_key) DO UPDATE SET
		   room = excluded.room,
		   actor = excluded.actor,
		   rev = excluded.rev,
		   payload_json = excluded.payload_json,
		   updated_at = excluded.updated_at`,
		clean.Key, clean.Room, clean.Actor, clean.Rev, string(raw), clean.UpdatedAt,
	)
	return err
}

func upsertMessageTx(tx *sql.Tx, sessionKey string, msg protocol.DirectMessage) error {
	return writeMessageTx(tx, sessionKey, msg, false)
}

func writeMessageTx(tx *sql.Tx, sessionKey string, msg protocol.DirectMessage, insertOnly bool) error {
	if strings.TrimSpace(msg.ID) == "" {
		msg.ID = fmt.Sprintf("m-%d-%d", time.Now().UnixNano(), msg.Seq)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	retracted := 0
	if msg.Retracted {
		retracted = 1
	}
	query := `INSERT INTO direct_messages(id, session_key, seq, role, content, retracted, payload_json, timestamp)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`
	if insertOnly {
		query += ` ON CONFLICT(id) DO NOTHING`
	} else {
		query += ` ON CONFLICT(id) DO UPDATE SET
		   session_key = excluded.session_key,
		   seq = excluded.seq,
		   role = excluded.role,
		   content = excluded.content,
		   retracted = excluded.retracted,
		   payload_json = excluded.payload_json,
		   timestamp = excluded.timestamp`
	}
	result, err := tx.Exec(query, msg.ID, sessionKey, msg.Seq, msg.Role, msg.Content, retracted, string(raw), msg.Timestamp)
	if err != nil || !insertOnly {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errArchiveRestoreConflict
	}
	return nil
}

func upsertArchiveTx(tx *sql.Tx, entry protocol.DirectArchiveEntry, sess protocol.DirectSession, msgs []protocol.DirectMessage) error {
	cleanSess := sess
	cleanSess.Running = false
	cleanSess.Compacting = false
	metaRaw, err := json.Marshal(sqliteArchiveMeta{
		Entry:   entry,
		Session: cleanSess,
	})
	if err != nil {
		return err
	}
	if msgs == nil {
		msgs = []protocol.DirectMessage{}
	}
	msgsRaw, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`INSERT INTO direct_archives(id, project, room, actor, archived_at, meta_json, messages_json)
		 VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   project = excluded.project,
		   room = excluded.room,
		   actor = excluded.actor,
		   archived_at = excluded.archived_at,
		   meta_json = excluded.meta_json,
		   messages_json = excluded.messages_json`,
		entry.ID, entry.Project, entry.Room, entry.Actor, entry.ArchivedAt, string(metaRaw), string(msgsRaw),
	)
	return err
}

// LoadAllThreads hydrates all persisted direct threads with a bounded hot message window
// plus exact total message count, max seq, and unread count from SQLite.
func (s *SQLiteStore) LoadAllThreads(hotWindow int) ([]SQLiteLoadedThread, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, nil
	}

	rows, err := s.db.Query(`SELECT session_key, rev, payload_json FROM direct_threads`)
	if err != nil {
		return nil, err
	}
	var sessions []protocol.DirectSession
	for rows.Next() {
		var key, payload string
		var rev int64
		if err := rows.Scan(&key, &rev, &payload); err != nil {
			continue
		}
		var sess protocol.DirectSession
		if json.Unmarshal([]byte(payload), &sess) != nil || strings.TrimSpace(sess.Actor) == "" {
			continue
		}
		sess.Key = key
		if rev > sess.Rev {
			sess.Rev = rev
		}
		if sess.Rev < 1 {
			sess.Rev = 1
		}
		sess.Running = false
		sess.Compacting = false
		sessions = append(sessions, sess)
	}
	_ = rows.Close()

	out := make([]SQLiteLoadedThread, 0, len(sessions))
	for _, sess := range sessions {
		var totalMsgs, maxSeq, unreadCount int
		err := s.db.QueryRow(
			`SELECT COUNT(*), COALESCE(MAX(seq), 0),
			        COALESCE(SUM(CASE WHEN role <> 'user' AND retracted = 0 AND seq > ? THEN 1 ELSE 0 END), 0)
			 FROM direct_messages WHERE session_key = ?`,
			sess.LastReadSeq, sess.Key,
		).Scan(&totalMsgs, &maxSeq, &unreadCount)
		if err != nil {
			continue
		}

		var hotMsgs []protocol.DirectMessage
		var evictedChars, evictedTokens int
		if hotWindow > 0 && totalMsgs > hotWindow {
			mRows, mErr := s.db.Query(
				`SELECT payload_json FROM (
					SELECT seq, payload_json FROM direct_messages
					WHERE session_key = ?
					ORDER BY seq DESC
					LIMIT ?
				) ORDER BY seq ASC`,
				sess.Key, hotWindow,
			)
			if mErr == nil {
				hotMsgs = scanDirectMessages(mRows)
				_ = mRows.Close()
			}
			if len(hotMsgs) > 0 {
				eRows, eErr := s.db.Query(
					`SELECT payload_json FROM direct_messages
					 WHERE session_key = ? AND seq < ?`,
					sess.Key, hotMsgs[0].Seq,
				)
				if eErr == nil {
					for eRows.Next() {
						var payload string
						if err := eRows.Scan(&payload); err != nil {
							continue
						}
						var msg protocol.DirectMessage
						if json.Unmarshal([]byte(payload), &msg) == nil {
							c, t := directMessageContextSize(msg)
							evictedChars += c
							evictedTokens += t
						}
					}
					_ = eRows.Close()
				}
			}
		} else {
			mRows, mErr := s.db.Query(
				`SELECT payload_json FROM direct_messages WHERE session_key = ? ORDER BY seq ASC`,
				sess.Key,
			)
			if mErr == nil {
				hotMsgs = scanDirectMessages(mRows)
				_ = mRows.Close()
			}
		}
		sess.MessageCount = totalMsgs
		sess.UnreadCount = unreadCount
		out = append(out, SQLiteLoadedThread{
			Session:       sess,
			HotMessages:   hotMsgs,
			TotalMessages: totalMsgs,
			MaxSeq:        maxSeq,
			UnreadCount:   unreadCount,
			EvictedChars:  evictedChars,
			EvictedTokens: evictedTokens,
		})
	}
	return out, nil
}

func scanDirectMessages(rows *sql.Rows) []protocol.DirectMessage {
	var msgs []protocol.DirectMessage
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			continue
		}
		var msg protocol.DirectMessage
		if json.Unmarshal([]byte(payload), &msg) == nil {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

// LoadThreadMessages reads the complete, untruncated message history for sessionKey in seq order.
func (s *SQLiteStore) LoadThreadMessages(sessionKey string) ([]protocol.DirectMessage, error) {
	if s == nil {
		return nil, errSQLiteClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, errSQLiteClosed
	}
	rows, err := s.db.Query(
		`SELECT id, seq, payload_json FROM direct_messages WHERE session_key = ? ORDER BY seq ASC`,
		sessionKey,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []protocol.DirectMessage
	for rows.Next() {
		var id, payload string
		var seq int
		if err := rows.Scan(&id, &seq, &payload); err != nil {
			return nil, err
		}
		var msg protocol.DirectMessage
		if err := json.Unmarshal([]byte(payload), &msg); err != nil {
			return nil, err
		}
		if msg.ID != id || msg.Seq != seq {
			return nil, fmt.Errorf("message payload mismatch at seq %d", seq)
		}
		msgs = append(msgs, msg)
	}
	return msgs, rows.Err()
}

// CountUnread computes exact unread count across the full SQLite message table for sessionKey.
func (s *SQLiteStore) CountUnread(sessionKey string, lastReadSeq int) (int, error) {
	if s == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return 0, nil
	}
	var unread int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM direct_messages
		 WHERE session_key = ? AND role <> 'user' AND retracted = 0 AND seq > ?`,
		sessionKey, lastReadSeq,
	).Scan(&unread)
	return unread, err
}

// GetMessageByID loads one message from SQLite by sessionKey and exact message ID.
func (s *SQLiteStore) GetMessageByID(sessionKey, messageID string) (protocol.DirectMessage, bool, error) {
	if s == nil {
		return protocol.DirectMessage{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return protocol.DirectMessage{}, false, nil
	}
	var payload string
	err := s.db.QueryRow(
		`SELECT payload_json FROM direct_messages WHERE session_key = ? AND id = ?`,
		sessionKey, messageID,
	).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.DirectMessage{}, false, nil
	}
	if err != nil {
		return protocol.DirectMessage{}, false, err
	}
	var msg protocol.DirectMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		return protocol.DirectMessage{}, false, err
	}
	return msg, true, nil
}

// UpsertThread persists thread metadata + rev inside a transaction.
func (s *SQLiteStore) UpsertThread(sess protocol.DirectSession) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertThreadTx(tx, sess); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// AppendThreadMessage atomically updates the thread metadata and appends one message row.
func (s *SQLiteStore) AppendThreadMessage(sess protocol.DirectSession, msg protocol.DirectMessage) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertThreadTx(tx, sess); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := upsertMessageTx(tx, sess.Key, msg); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// UpdateMessageAndThread atomically updates a single message row (e.g. retraction) and its thread.
func (s *SQLiteStore) UpdateMessageAndThread(sess protocol.DirectSession, msg protocol.DirectMessage) error {
	return s.AppendThreadMessage(sess, msg)
}

// ReplaceThreadAndMessages atomically replaces a thread and its full message list (Reset/Compact/Fork).
func (s *SQLiteStore) ReplaceThreadAndMessages(sess protocol.DirectSession, msgs []protocol.DirectMessage) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertThreadTx(tx, sess); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM direct_messages WHERE session_key = ?`, sess.Key); err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, msg := range msgs {
		if err := upsertMessageTx(tx, sess.Key, msg); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// restoreArchive also guards against active rows missed during startup and message IDs
// still owned by renamed sessions. Both histories share the same commit boundary.
func (s *SQLiteStore) restoreArchive(sess protocol.DirectSession, msgs []protocol.DirectMessage, rec *WebLLMSessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var active bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_messages WHERE session_key = ?)`, sess.Key).Scan(&active); err != nil {
		return err
	}
	if active {
		return errArchiveRestoreConflict
	}
	if rec != nil {
		var raw []byte
		err := tx.QueryRow(`SELECT record_json FROM webllm_sessions WHERE session_key = ?`, sess.Key).Scan(&raw)
		if err == nil {
			prev, err := parseAndVerifyRecord(raw)
			if err != nil {
				return err
			}
			if prev.HasPriorHistory() {
				return errArchiveRestoreConflict
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if err := upsertThreadTx(tx, sess); err != nil {
		return err
	}
	for _, msg := range msgs {
		if err := writeMessageTx(tx, sess.Key, msg, true); err != nil {
			return err
		}
	}
	if rec != nil {
		raw, err := marshalRecordWithChecksumLocked(rec)
		if err != nil {
			return err
		}
		if err := upsertWebLLMSessionTx(tx, sess.Key, sess.Room, sess.Actor, raw, rec.UpdatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteMessagesByIDs removes specific message IDs and updates the parent thread atomically (RetractLastTurn).
func (s *SQLiteStore) DeleteMessagesByIDs(sess protocol.DirectSession, ids []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertThreadTx(tx, sess); err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM direct_messages WHERE session_key = ? AND id = ?`, sess.Key, id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// RenameThread atomically rekeys a thread and all of its persisted messages (preserving >400 history).
func (s *SQLiteStore) RenameThread(oldKey string, newSess protocol.DirectSession) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertThreadTx(tx, newSess); err != nil {
		_ = tx.Rollback()
		return err
	}
	if oldKey != "" && oldKey != newSess.Key {
		if _, err := tx.Exec(`UPDATE direct_messages SET session_key = ? WHERE session_key = ?`, newSess.Key, oldKey); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`DELETE FROM direct_threads WHERE session_key = ?`, oldKey); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// DeleteThread removes a thread and cascades deletion to its messages.
func (s *SQLiteStore) DeleteThread(sessionKey string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	_, err := s.db.Exec(`DELETE FROM direct_threads WHERE session_key = ?`, sessionKey)
	return err
}

// SaveArchive persists an archived thread inside direct_archives and optionally deletes
// the active thread (when deleteThreadKey != "") in the same ACID transaction.
func (s *SQLiteStore) SaveArchive(entry protocol.DirectArchiveEntry, sess protocol.DirectSession, msgs []protocol.DirectMessage, deleteThreadKey string) error {
	if strings.TrimSpace(deleteThreadKey) != "" {
		if sess.Key != deleteThreadKey {
			return errors.New("archive source key mismatch")
		}
		return s.saveArchive(entry, sess, msgs, deleteThreadKey, len(msgs))
	}
	return s.saveArchive(entry, sess, msgs, deleteThreadKey, -1)
}

func (s *SQLiteStore) saveArchive(entry protocol.DirectArchiveEntry, sess protocol.DirectSession, msgs []protocol.DirectMessage, deleteThreadKey string, sourceCount int) error {
	if s == nil {
		return errSQLiteClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return errSQLiteClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if sourceCount >= 0 {
		// Startup rebuilds counts from surviving rows. Compare the persisted count too,
		// before removing the source or omitting an in-flight message from a snapshot.
		var stored, declared int
		err := tx.QueryRow(`SELECT (SELECT count(*) FROM direct_messages WHERE session_key = ?),
			COALESCE((SELECT json_extract(payload_json, '$.messageCount') FROM direct_threads WHERE session_key = ?), 0)`,
			sess.Key, sess.Key).Scan(&stored, &declared)
		if err != nil {
			return archiveReadError(err)
		}
		if stored != sourceCount || declared > stored {
			return archiveReadError(fmt.Errorf("expected %d messages, found %d", max(sourceCount, declared), stored))
		}
	}
	if sourceCount != 0 {
		if err := upsertArchiveTx(tx, entry, sess, msgs); err != nil {
			return err
		}
	}
	if strings.TrimSpace(deleteThreadKey) != "" {
		if _, err := tx.Exec(`DELETE FROM direct_threads WHERE session_key = ?`, deleteThreadKey); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListArchives returns all persisted archive entries ordered newest first.
func (s *SQLiteStore) ListArchives() ([]protocol.DirectArchiveEntry, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT meta_json FROM direct_archives ORDER BY archived_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.DirectArchiveEntry
	for rows.Next() {
		var metaRaw string
		if err := rows.Scan(&metaRaw); err != nil {
			continue
		}
		var meta sqliteArchiveMeta
		if json.Unmarshal([]byte(metaRaw), &meta) == nil && meta.Entry.ID != "" {
			out = append(out, meta.Entry)
		}
	}
	return out, nil
}

// Before truncation respected UTF-8 boundaries, SQLite kept the raw ID while
// encoding/json replaced each incomplete byte in the listed ID with U+FFFD.
func (s *SQLiteStore) legacyArchiveIDLocked(listedID string) (string, error) {
	rows, err := s.db.Query(`SELECT id FROM direct_archives`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var match string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		if !utf8.ValidString(id) && string([]rune(id)) == listedID {
			if match != "" {
				return "", errors.New("ambiguous legacy archive ID")
			}
			match = id
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if match == "" {
		return "", sql.ErrNoRows
	}
	return match, nil
}

// ReadArchive reads one archived direct conversation by exact ID from SQLite.
func (s *SQLiteStore) ReadArchive(archiveID string) (protocol.DirectArchiveEntry, protocol.DirectSession, []protocol.DirectMessage, error) {
	if s == nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, errSQLiteClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, errSQLiteClosed
	}
	var metaRaw, msgsRaw string
	const query = `SELECT meta_json, messages_json FROM direct_archives WHERE id = ?`
	err := s.db.QueryRow(query, archiveID).Scan(&metaRaw, &msgsRaw)
	if errors.Is(err, sql.ErrNoRows) && strings.ContainsRune(archiveID, utf8.RuneError) {
		var legacyID string
		legacyID, err = s.legacyArchiveIDLocked(archiveID)
		if err == nil {
			err = s.db.QueryRow(query, legacyID).Scan(&metaRaw, &msgsRaw)
		}
	}
	if err != nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, err
	}
	var meta sqliteArchiveMeta
	if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, err
	}
	var msgs []protocol.DirectMessage
	if err := json.Unmarshal([]byte(msgsRaw), &msgs); err != nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, err
	}
	return meta.Entry, meta.Session, msgs, nil
}

func escapeSQLLike(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(q)
}

func hasNonASCIICaseFoldableLetter(s string) bool {
	for _, r := range s {
		if r > 0x7f && (unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r)) {
			return true
		}
	}
	return false
}

// SearchDirectMessages queries non-retracted direct messages across ALL threads (including
// full history beyond the 400-message in-memory hot window) using SQLite indexes.
func (s *SQLiteStore) SearchDirectMessages(query string, limit int) ([]SQLiteDirectSearchRow, error) {
	if s == nil {
		return nil, nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, nil
	}

	var rows *sql.Rows
	var err error
	nonASCII := hasNonASCIICaseFoldableLetter(q)
	lowerQ := strings.ToLower(q)
	if nonASCII {
		rows, err = s.db.Query(
			`SELECT t.payload_json, m.payload_json
			 FROM direct_messages m
			 JOIN direct_threads t ON t.session_key = m.session_key
			 WHERE m.retracted = 0
			 ORDER BY m.timestamp DESC, m.seq DESC
			 LIMIT ?`,
			maxNonASCIISearchScan,
		)
	} else {
		pattern := "%" + escapeSQLLike(q) + "%"
		if limit > 0 {
			rows, err = s.db.Query(
				`SELECT t.payload_json, m.payload_json
				 FROM direct_messages m
				 JOIN direct_threads t ON t.session_key = m.session_key
				 WHERE m.retracted = 0 AND m.content LIKE ? ESCAPE '\'
				 ORDER BY m.timestamp DESC, m.seq DESC
				 LIMIT ?`,
				pattern, limit,
			)
		} else {
			rows, err = s.db.Query(
				`SELECT t.payload_json, m.payload_json
				 FROM direct_messages m
				 JOIN direct_threads t ON t.session_key = m.session_key
				 WHERE m.retracted = 0 AND m.content LIKE ? ESCAPE '\'
				 ORDER BY m.timestamp DESC, m.seq DESC`,
				pattern,
			)
		}
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SQLiteDirectSearchRow
	for rows.Next() {
		var threadRaw, msgRaw string
		if err := rows.Scan(&threadRaw, &msgRaw); err != nil {
			continue
		}
		var sess protocol.DirectSession
		var msg protocol.DirectMessage
		if json.Unmarshal([]byte(threadRaw), &sess) != nil || json.Unmarshal([]byte(msgRaw), &msg) != nil {
			continue
		}
		if msg.Retracted {
			continue
		}
		if nonASCII && !strings.Contains(strings.ToLower(msg.Content), lowerQ) {
			continue
		}
		out = append(out, SQLiteDirectSearchRow{
			Session: sess,
			Message: msg,
		})
		if nonASCII && limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// SearchArchives queries archived direct threads in SQLite whose messages payload matches query.
func (s *SQLiteStore) SearchArchives(query string) ([]SQLiteArchiveRecord, error) {
	if s == nil {
		return nil, nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, nil
	}

	var rows *sql.Rows
	var err error
	if hasNonASCIICaseFoldableLetter(q) {
		rows, err = s.db.Query(`SELECT meta_json, messages_json FROM direct_archives ORDER BY archived_at DESC`)
	} else {
		pattern := "%" + escapeSQLLike(q) + "%"
		rows, err = s.db.Query(
			`SELECT meta_json, messages_json FROM direct_archives
			 WHERE messages_json LIKE ? ESCAPE '\'
			 ORDER BY archived_at DESC`,
			pattern,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SQLiteArchiveRecord
	for rows.Next() {
		var metaRaw, msgsRaw string
		if err := rows.Scan(&metaRaw, &msgsRaw); err != nil {
			continue
		}
		var meta sqliteArchiveMeta
		var msgs []protocol.DirectMessage
		if json.Unmarshal([]byte(metaRaw), &meta) != nil || json.Unmarshal([]byte(msgsRaw), &msgs) != nil {
			continue
		}
		out = append(out, SQLiteArchiveRecord{
			Entry:    meta.Entry,
			Session:  meta.Session,
			Messages: msgs,
		})
	}
	return out, nil
}

func upsertWebLLMSessionTx(tx *sql.Tx, key, room, actor string, recordJSON []byte, updatedAt string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	if strings.TrimSpace(updatedAt) == "" {
		updatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := tx.Exec(
		`INSERT INTO webllm_sessions(session_key, room, actor, record_json, updated_at)
		 VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(session_key) DO UPDATE SET
		   room = excluded.room,
		   actor = excluded.actor,
		   record_json = excluded.record_json,
		   updated_at = excluded.updated_at`,
		key, strings.TrimSpace(room), strings.TrimSpace(actor), string(recordJSON), updatedAt,
	)
	return err
}

// UpsertWebLLMSession atomically persists one WebLLMSessionRecord JSON payload into SQLite.
func (s *SQLiteStore) UpsertWebLLMSession(key, room, actor string, recordJSON []byte, updatedAt string) error {
	if s == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertWebLLMSessionTx(tx, key, room, actor, recordJSON, updatedAt); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// LoadAllWebLLMSessions returns every persisted WebLLM session JSON payload keyed by session_key.
func (s *SQLiteStore) LoadAllWebLLMSessions() (map[string][]byte, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT session_key, record_json FROM webllm_sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string][]byte)
	for rows.Next() {
		var key, payload string
		if err := rows.Scan(&key, &payload); err != nil {
			continue
		}
		out[key] = []byte(payload)
	}
	return out, rows.Err()
}

// DeleteWebLLMSession removes a single WebLLM session row by session_key.
func (s *SQLiteStore) DeleteWebLLMSession(key string) error {
	if s == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM webllm_sessions WHERE session_key = ?`, key)
	return err
}

// RenameWebLLMSession atomically upserts the renamed record under newKey and removes oldKey in one transaction.
func (s *SQLiteStore) RenameWebLLMSession(oldKey, newKey, room, actor string, recordJSON []byte, updatedAt string) error {
	if s == nil {
		return nil
	}
	oldKey = strings.TrimSpace(oldKey)
	newKey = strings.TrimSpace(newKey)
	if newKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertWebLLMSessionTx(tx, newKey, room, actor, recordJSON, updatedAt); err != nil {
		_ = tx.Rollback()
		return err
	}
	if oldKey != "" && oldKey != newKey {
		if _, err := tx.Exec(`DELETE FROM webllm_sessions WHERE session_key = ?`, oldKey); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}
