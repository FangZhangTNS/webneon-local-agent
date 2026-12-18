package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
)

const (
	// WebLLMDBSchemaVersion tracks the on-disk record format under ~/.webllm-local-agent/webllm-db/.
	WebLLMDBSchemaVersion = 1

	// WebLLMSyncStatus constants reported in local DB records and DirectSession.LocalDB.
	WebLLMSyncLocalOnly     = "local_only"
	WebLLMSyncSynced        = "synced"
	WebLLMSyncDriftDetected = "drift_detected"
	WebLLMSyncRecovered     = "recovered"

	// Cloud drift / loss reason codes.
	DriftNone                 = ""
	DriftAccountSwitched      = "account_switched"
	DriftCloudSessionLost     = "cloud_session_lost"
	DriftCloudSessionEmpty    = "cloud_session_empty"
	DriftCloudContentMismatch = "cloud_content_mismatch"

	// WebLLMTailAnchorRunes is the normalized trailing rune count used to verify cloud text parity.
	WebLLMTailAnchorRunes = 120

	// webLLMHydrationMarginTokens reserves overhead for recovery headers and framing
	// so total rebuilt prompts stay strictly under WebLLMAutoCompactThreshold (400K).
	webLLMHydrationMarginTokens = 2000

	maxRecoveryAuditEvents = 50
)

var (
	reGeminiAuthUser = regexp.MustCompile(`/u/(\d+)(?:/|$|\?)`)
	reGeminiChatID   = regexp.MustCompile(`/app/([a-zA-Z0-9_-]{8,})`)
)

// WebLLMDBMessage is a single persisted message row in the local WebLLM truth database.
type WebLLMDBMessage struct {
	ID              string `json:"id"`
	DirectMessageID string `json:"directMessageId,omitempty"`
	Role            string `json:"role"` // "user" | "assistant" | "system"
	Content         string `json:"content"`
	CharCount       int    `json:"charCount"`
	EstTokens       int    `json:"estTokens"`
	SHA256          string `json:"sha256"`
	CreatedAt       string `json:"createdAt"`
	AccountID       string `json:"accountId,omitempty"`
	Synced          bool   `json:"synced"`
}

// WebLLMRecoveryEvent records one detected drift/loss event and subsequent rebuild.
type WebLLMRecoveryEvent struct {
	At              string `json:"at"`
	Reason          string `json:"reason"`
	Detail          string `json:"detail,omitempty"`
	PrevAccountID   string `json:"prevAccountId,omitempty"`
	NextAccountID   string `json:"nextAccountId,omitempty"`
	PrevCloudURL    string `json:"prevCloudUrl,omitempty"`
	NextCloudURL    string `json:"nextCloudUrl,omitempty"`
	LoadedMessages  int    `json:"loadedMessages"`
	DroppedMessages int    `json:"droppedMessages,omitempty"`
}

// WebLLMSessionRecord is the authoritative on-disk truth record for one WebLLM conversation.
type WebLLMSessionRecord struct {
	Version int `json:"version"`

	SessionID string `json:"sessionId"`
	Room      string `json:"room,omitempty"`
	Actor     string `json:"actor"`
	CWD       string `json:"cwd,omitempty"`
	Project   string `json:"project,omitempty"`

	// Current cloud binding snapshot
	AccountID             string `json:"accountId,omitempty"`
	AuthUser              int    `json:"authUser"`
	HasAuthUser           bool   `json:"hasAuthUser,omitempty"`
	CloudURL              string `json:"cloudUrl,omitempty"`
	CloudChatID           string `json:"cloudChatId,omitempty"`
	CloudSyncedTurns      int    `json:"cloudSyncedTurns"`
	CloudSyncedUserCount  int    `json:"cloudSyncedUserCount,omitempty"`
	CloudSyncedModelCount int    `json:"cloudSyncedModelCount,omitempty"`
	CloudSyncedChars      int    `json:"cloudSyncedChars"`
	LastAssistantHash     string `json:"lastAssistantHash,omitempty"`
	LastAssistantTail     string `json:"lastAssistantTail,omitempty"`
	LastAssistantLen      int    `json:"lastAssistantLen,omitempty"`
	LastUserTail          string `json:"lastUserTail,omitempty"`

	// Compaction baseline (compatible with 400K proactive OpenCode rollover compaction)
	CompactionSummary       string `json:"compactionSummary,omitempty"`
	CompactionSummaryAt     string `json:"compactionSummaryAt,omitempty"`
	CompactionCount         int    `json:"compactionCount,omitempty"`
	CompactionBaselineIndex int    `json:"compactionBaselineIndex,omitempty"`

	// Full local conversation history
	Messages []WebLLMDBMessage `json:"messages"`

	// Recovery & verification audit fields
	RecoveryCount      int                   `json:"recoveryCount"`
	LastRecoveryAt     string                `json:"lastRecoveryAt,omitempty"`
	LastRecoveryReason string                `json:"lastRecoveryReason,omitempty"`
	LastVerifiedAt     string                `json:"lastVerifiedAt,omitempty"`
	SyncStatus         string                `json:"syncStatus"`
	RecoveryHistory    []WebLLMRecoveryEvent `json:"recoveryHistory,omitempty"`

	UpdatedAt    string `json:"updatedAt"`
	RecordSHA256 string `json:"recordSha256,omitempty"`
}

// CloudInspectSnapshot is the live DOM fingerprint returned by the Chrome MV3 extension `worker.inspect`.
type CloudInspectSnapshot struct {
	Exists         bool   `json:"exists"`
	Alive          bool   `json:"alive"`
	Slot           string `json:"slot,omitempty"`
	TabID          int    `json:"tabId,omitempty"`
	WindowID       int    `json:"windowId,omitempty"`
	SlotAuthUser   *int   `json:"slotAuthUser,omitempty"`
	ActualAuthUser *int   `json:"actualAuthUser,omitempty"`
	URL            string `json:"url,omitempty"`
	Path           string `json:"path,omitempty"`
	ChatID         string `json:"chatId,omitempty"`
	Captcha        bool   `json:"captcha,omitempty"`
	SignedOut      bool   `json:"signedOut,omitempty"`
	ErrorPage      bool   `json:"errorPage,omitempty"`
	Reason         string `json:"reason,omitempty"`
	UserCount      int    `json:"userCount"`
	ModelCount     int    `json:"modelCount"`
	UserChars      int    `json:"userChars"`
	ModelChars     int    `json:"modelChars"`
	TotalChars     int    `json:"totalChars"`
	LastUserTail   string `json:"lastUserTail,omitempty"`
	LastUserLen    int    `json:"lastUserLen,omitempty"`
	LastModelTail  string `json:"lastModelTail,omitempty"`
	LastModelLen   int    `json:"lastModelLen,omitempty"`
}

// CloudDriftDecision reports whether the bound cloud session matches local truth or requires rebuild.
type CloudDriftDecision struct {
	NeedRebuild bool   `json:"needRebuild"`
	Reason      string `json:"reason,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// WebLLMTurnCommitInput commits a completed WebLLM turn and its refreshed cloud binding snapshot.
type WebLLMTurnCommitInput struct {
	SessionID                string
	Room                     string
	Actor                    string
	CWD                      string
	Project                  string
	AccountID                string
	AuthUser                 int
	HasAuthUser              bool
	CloudURL                 string
	CloudChatID              string
	UserDirectMessageID      string
	AssistantDirectMessageID string
	UserContent              string
	AssistantContent         string
	CloudLastReplyText       string // Raw DOM reply text observed on cloud (falls back to AssistantContent)
	Inspect                  *CloudInspectSnapshot
	Recovered                bool
	RecoveryReason           string
	RecoveryDetail           string
	LoadedMessages           int
	DroppedMessages          int
}

// WebLLMInterruptedTurnInput gently reconciles local DB cloud anchors after a turn
// that ended with runErr != nil even though the message already reached the cloud tab
// and produced a partial/latest reply, preventing false-positive rebuilds on the next turn.
type WebLLMInterruptedTurnInput struct {
	SessionID          string
	Room               string
	Actor              string
	CWD                string
	Project            string
	AccountID          string
	AuthUser           int
	HasAuthUser        bool
	CloudURL           string
	CloudChatID        string
	CloudLastReplyText string
	Inspect            *CloudInspectSnapshot
}

// HydrationHistoryResult holds the budget-controlled local history payload rendered for a rebuilt cloud session.
type HydrationHistoryResult struct {
	Text            string
	LoadedMessages  int
	TotalMessages   int
	DroppedMessages int
	Truncated       bool
	IncludesSummary bool
	EstimatedTokens int
	BudgetTokens    int
}

// WebLLMDBHealth summarizes local WebLLM DB capacity and persistence health
// for diagnostic bundles and observability.
type WebLLMDBHealth struct {
	Dir             string `json:"dir"`
	Storage         string `json:"storage,omitempty"`
	SessionCount    int    `json:"sessionCount"`
	TotalMessages   int    `json:"totalMessages"`
	WriteErrorCount uint64 `json:"writeErrorCount"`
	LastWriteErr    string `json:"lastWriteErr,omitempty"`
	LastWriteErrAt  string `json:"lastWriteErrAt,omitempty"`
}

// WebLLMDB manages atomic, checksum-verified per-session local truth records.
// When backed by SQLiteStore (the production path via DirectChatManager), all
// records are persisted in the shared WAL database (`webllm_sessions` table)
// with zero per-session JSON file churn; standalone NewWebLLMDB retains
// legacy directory JSON compatibility for isolated callers.
type WebLLMDB struct {
	mu              sync.Mutex
	dir             string
	sqlStore        *SQLiteStore
	ownsSQLStore    bool
	records         map[string]*WebLLMSessionRecord
	writeErrorCount uint64
	lastWriteErr    string
	lastWriteErrAt  string
}

// NewWebLLMDB initializes and loads all persisted WebLLM session records from dataDir/webllm-db.
func NewWebLLMDB(dataDir string) *WebLLMDB {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	dir := filepath.Join(dataDir, "webllm-db")
	_ = os.MkdirAll(dir, 0o755)
	db := &WebLLMDB{
		dir:     dir,
		records: make(map[string]*WebLLMSessionRecord),
	}
	db.loadAll()
	return db
}

// NewWebLLMDBWithSQLite initializes a WebLLMDB backed by SQLite WAL (`webllm_sessions` table).
// When sqlStore is non-nil (e.g. shared from DirectChatManager), WebLLMDB reuses the same single
// SQLite connection pool without closing it on Close(). When sqlStore is nil, it opens
// <dataDir>/webllm-local-agent.db itself and takes ownership so Close() releases it cleanly.
func NewWebLLMDBWithSQLite(dataDir string, sqlStore *SQLiteStore) *WebLLMDB {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	dir := filepath.Join(dataDir, "webllm-db")
	owns := false
	if sqlStore == nil {
		opened, err := OpenSQLiteStore(dataDir)
		if err != nil {
			slog.Warn("webllm_db sqlite open failed; falling back to legacy JSON directory", "dataDir", dataDir, "err", err)
			_ = os.MkdirAll(dir, 0o755)
		} else {
			sqlStore = opened
			owns = true
		}
	}
	db := &WebLLMDB{
		dir:          dir,
		sqlStore:     sqlStore,
		ownsSQLStore: owns,
		records:      make(map[string]*WebLLMSessionRecord),
	}
	db.loadAll()
	return db
}

// Close releases the underlying SQLiteStore when owned by this WebLLMDB instance.
// Shared stores passed into NewWebLLMDBWithSQLite are left open for their owner.
func (db *WebLLMDB) Close() error {
	if db == nil {
		return nil
	}
	db.mu.Lock()
	var toClose *SQLiteStore
	if db.ownsSQLStore && db.sqlStore != nil {
		toClose = db.sqlStore
		db.sqlStore = nil
		db.ownsSQLStore = false
	}
	db.mu.Unlock()
	if toClose != nil {
		return toClose.Close()
	}
	return nil
}

// Dir returns the SQLite database path when backed by SQLite, or the legacy JSON directory otherwise.
func (db *WebLLMDB) Dir() string {
	if db == nil {
		return ""
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.sqlStore != nil {
		return db.sqlStore.Path()
	}
	return db.dir
}

// Health returns a thread-safe health snapshot including persistence write error telemetry.
func (db *WebLLMDB) Health() WebLLMDBHealth {
	if db == nil {
		return WebLLMDBHealth{}
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	totalMsgs := 0
	for _, rec := range db.records {
		if rec != nil {
			totalMsgs += len(rec.Messages)
		}
	}
	dir := db.dir
	storage := "json"
	if db.sqlStore != nil {
		dir = db.sqlStore.Path()
		storage = "sqlite"
	}
	return WebLLMDBHealth{
		Dir:             dir,
		Storage:         storage,
		SessionCount:    len(db.records),
		TotalMessages:   totalMsgs,
		WriteErrorCount: db.writeErrorCount,
		LastWriteErr:    db.lastWriteErr,
		LastWriteErrAt:  db.lastWriteErrAt,
	}
}

func (db *WebLLMDB) recordWriteErrLocked(sessionID, op string, err error) {
	if err == nil {
		return
	}
	db.writeErrorCount++
	db.lastWriteErr = err.Error()
	db.lastWriteErrAt = time.Now().UTC().Format(time.RFC3339)
	slog.Warn("webllm_db persist failed",
		"op", op,
		"sessionId", sessionID,
		"err", err,
		"writeErrorCount", db.writeErrorCount,
	)
}

func (db *WebLLMDB) persistLocked(rec *WebLLMSessionRecord, op string) {
	if err := db.saveLocked(rec); err != nil {
		sessionID := ""
		if rec != nil {
			sessionID = rec.SessionID
		}
		db.recordWriteErrLocked(sessionID, op, err)
	}
}

func (db *WebLLMDB) filePathFor(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return filepath.Join(db.dir, "default.json")
	}
	safe := sanitizeDirectFilename(trimmed)
	if safe == "" {
		safe = "default"
	}
	return filepath.Join(db.dir, safe+".json")
}

func computeRecordSHA256(rec WebLLMSessionRecord) string {
	rec.RecordSHA256 = ""
	raw, err := json.Marshal(rec)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func parseAndVerifyRecord(raw []byte) (*WebLLMSessionRecord, error) {
	var rec WebLLMSessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rec.SessionID) == "" {
		return nil, fmt.Errorf("empty sessionId")
	}
	if rec.RecordSHA256 != "" {
		expected := computeRecordSHA256(rec)
		if expected != rec.RecordSHA256 {
			return nil, fmt.Errorf("checksum mismatch: want %s got %s", rec.RecordSHA256, expected)
		}
	}
	if rec.Version == 0 {
		rec.Version = WebLLMDBSchemaVersion
	}
	if rec.SyncStatus == "" {
		rec.SyncStatus = WebLLMSyncLocalOnly
	}
	return &rec, nil
}

func readAndVerifyRecord(path string) (*WebLLMSessionRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseAndVerifyRecord(raw)
}

func (db *WebLLMDB) loadAll() {
	if db.sqlStore != nil {
		rows, err := db.sqlStore.LoadAllWebLLMSessions()
		if err != nil {
			slog.Warn("webllm_db sqlite LoadAllWebLLMSessions failed", "err", err)
			return
		}
		for _, raw := range rows {
			rec, rErr := parseAndVerifyRecord(raw)
			if rErr != nil {
				continue
			}
			db.records[rec.SessionID] = rec
		}
		return
	}
	entries, err := os.ReadDir(db.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".json") {
			continue
		}
		fullPath := filepath.Join(db.dir, name)
		rec, rErr := readAndVerifyRecord(fullPath)
		if rErr != nil {
			// Primary file corrupt/truncated -> attempt lossless recovery from .bak copy.
			bakRec, bErr := readAndVerifyRecord(fullPath + ".bak")
			if bErr != nil {
				continue
			}
			rec = bakRec
		}
		db.records[rec.SessionID] = rec
	}
}

// marshalRecordWithChecksumLocked prepares record metadata, serializes it ONCE
// without RecordSHA256 to compute the checksum, and splices the digest directly
// into the compact JSON payload so SQLite persistence avoids double full-record marshaling.
func marshalRecordWithChecksumLocked(rec *WebLLMSessionRecord) ([]byte, error) {
	rec.Version = WebLLMDBSchemaVersion
	if rec.SyncStatus == "" {
		rec.SyncStatus = WebLLMSyncLocalOnly
	}
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	rec.RecordSHA256 = ""
	baseRaw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(baseRaw)
	hashHex := hex.EncodeToString(sum[:])
	rec.RecordSHA256 = hashHex

	if len(baseRaw) >= 2 && baseRaw[len(baseRaw)-1] == '}' {
		suffix := `,"recordSha256":"` + hashHex + `"}`
		out := make([]byte, 0, len(baseRaw)-1+len(suffix))
		out = append(out, baseRaw[:len(baseRaw)-1]...)
		out = append(out, suffix...)
		return out, nil
	}
	return json.Marshal(rec)
}

func (db *WebLLMDB) saveLocked(rec *WebLLMSessionRecord) error {
	if rec == nil || strings.TrimSpace(rec.SessionID) == "" {
		return nil
	}
	rawCompact, err := marshalRecordWithChecksumLocked(rec)
	if err != nil {
		return err
	}

	if db.sqlStore != nil {
		return db.sqlStore.UpsertWebLLMSession(rec.SessionID, rec.Room, rec.Actor, rawCompact, rec.UpdatedAt)
	}

	if err := os.MkdirAll(db.dir, 0o755); err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, rawCompact, "", "  "); err != nil {
		return err
	}
	raw := pretty.Bytes()

	dst := db.filePathFor(rec.SessionID)
	// Preserve previous valid version as .bak before atomic swap so power loss can never corrupt truth.
	if prev, pErr := os.ReadFile(dst); pErr == nil && len(prev) > 0 {
		_ = atomicWriteBytes(dst+".bak", prev)
	}
	return atomicWriteBytes(dst, raw)
}

func atomicWriteBytes(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".wgdb-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// On Windows, AV scanners may briefly touch the destination; retry rename briefly.
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		renameErr = os.Rename(tmpName, dst)
		if renameErr == nil {
			ok = true
			return nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	return renameErr
}

func cloneRecord(rec *WebLLMSessionRecord) *WebLLMSessionRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if len(rec.Messages) > 0 {
		cp.Messages = make([]WebLLMDBMessage, len(rec.Messages))
		copy(cp.Messages, rec.Messages)
	}
	if len(rec.RecoveryHistory) > 0 {
		cp.RecoveryHistory = make([]WebLLMRecoveryEvent, len(rec.RecoveryHistory))
		copy(cp.RecoveryHistory, rec.RecoveryHistory)
	}
	return &cp
}

func (db *WebLLMDB) getOrCreateLocked(sessionID, room, actor, cwd, project string) *WebLLMSessionRecord {
	sessionID = strings.TrimSpace(sessionID)
	rec, ok := db.records[sessionID]
	if !ok || rec == nil {
		rec = &WebLLMSessionRecord{
			Version:    WebLLMDBSchemaVersion,
			SessionID:  sessionID,
			Room:       strings.TrimSpace(room),
			Actor:      strings.TrimSpace(actor),
			CWD:        strings.TrimSpace(cwd),
			Project:    strings.TrimSpace(project),
			SyncStatus: WebLLMSyncLocalOnly,
			UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		}
		db.records[sessionID] = rec
		return rec
	}
	if r := strings.TrimSpace(room); r != "" {
		rec.Room = r
	}
	if a := strings.TrimSpace(actor); a != "" {
		rec.Actor = a
	}
	if c := strings.TrimSpace(cwd); c != "" {
		rec.CWD = c
	}
	if p := strings.TrimSpace(project); p != "" {
		rec.Project = p
	}
	return rec
}

// Get returns a deep copy of the session record if it exists.
func (db *WebLLMDB) Get(sessionID string) (*WebLLMSessionRecord, bool) {
	if db == nil {
		return nil, false
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return nil, false
	}
	return cloneRecord(rec), true
}

// EnsureSession updates metadata on a session record and returns a copy.
func (db *WebLLMDB) EnsureSession(sessionID, room, actor, cwd, project string) *WebLLMSessionRecord {
	if db == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec := db.getOrCreateLocked(sessionID, room, actor, cwd, project)
	db.persistLocked(rec, "EnsureSession")
	return cloneRecord(rec)
}

// Summary builds the compact protocol.DirectLocalDBSummary exposed in DirectSession.LocalDB.
func (db *WebLLMDB) Summary(sessionID string) *protocol.DirectLocalDBSummary {
	if db == nil {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return nil
	}
	return buildSummaryFromRecord(rec)
}

func buildSummaryFromRecord(rec *WebLLMSessionRecord) *protocol.DirectLocalDBSummary {
	if rec == nil {
		return nil
	}
	totalChars := 0
	totalTokens := 0
	for _, m := range rec.Messages {
		totalChars += m.CharCount
		totalTokens += m.EstTokens
	}
	status := rec.SyncStatus
	if status == "" {
		status = WebLLMSyncLocalOnly
	}
	return &protocol.DirectLocalDBSummary{
		SessionID:          rec.SessionID,
		AccountID:          rec.AccountID,
		AuthUser:           rec.AuthUser,
		HasAuthUser:        rec.HasAuthUser,
		CloudURL:           rec.CloudURL,
		CloudChatID:        rec.CloudChatID,
		MessageCount:       len(rec.Messages),
		TotalChars:         totalChars,
		EstimatedTokens:    totalTokens,
		SyncStatus:         status,
		RecoveryCount:      rec.RecoveryCount,
		LastRecoveryReason: rec.LastRecoveryReason,
		LastRecoveryAt:     rec.LastRecoveryAt,
		LastVerifiedAt:     rec.LastVerifiedAt,
	}
}

// HasPriorHistory reports whether rec contains prior conversation turns or a compaction baseline
// that must be preserved when creating or rebuilding a cloud session.
func (r *WebLLMSessionRecord) HasPriorHistory() bool {
	if r == nil {
		return false
	}
	if strings.TrimSpace(r.CompactionSummary) != "" {
		return true
	}
	for _, m := range r.Messages {
		if m.Role == "user" || m.Role == "assistant" {
			return true
		}
	}
	return r.CloudSyncedTurns > 0
}
