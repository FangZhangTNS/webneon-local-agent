package protocol

// DirectStep represents one tool or shell command executed inside a 1v1 Direct Chat turn
// (rendered as a collapsible Pi-style execution strip).
type DirectStep struct {
	Status          string `json:"status,omitempty"`
	Kind            string `json:"kind"` // "shell" | "tool" | "log" | "notice"
	Op              string `json:"op,omitempty"`
	Command         string `json:"command,omitempty"`
	CWD             string `json:"cwd,omitempty"`
	ExitCode        int    `json:"exitCode,omitempty"`
	ElapsedMs       int64  `json:"elapsedMs,omitempty"`
	OK              bool   `json:"ok"`
	Output          string `json:"output,omitempty"`
	OutputBytes     int    `json:"outputBytes,omitempty"`
	OutputTruncated bool   `json:"outputTruncated,omitempty"`
	Error           string `json:"error,omitempty"`
	Timestamp       string `json:"timestamp"`
}

// MessageReplyRef identifies a quoted/replied-to message persisted alongside a direct message.
type MessageReplyRef struct {
	ID      string `json:"id,omitempty"`
	Seq     uint64 `json:"seq,omitempty"`
	Actor   string `json:"actor,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
}

// DirectMessage is one user, assistant, or system message in a 1v1 Direct Chat thread.
type DirectMessage struct {
	ID           string           `json:"id"`
	Seq          int              `json:"seq"`
	Role         string           `json:"role"` // "user" | "assistant" | "system"
	Content      string           `json:"content"`
	Attachments  []string         `json:"attachments,omitempty"`
	Steps        []DirectStep     `json:"steps,omitempty"`
	ReplyTo      *MessageReplyRef `json:"replyTo,omitempty"`
	Retracted    bool             `json:"retracted,omitempty"`
	RetractedAt  string           `json:"retractedAt,omitempty"`
	RetractedBy  string           `json:"retractedBy,omitempty"`
	Backend      string           `json:"backend,omitempty"`
	Model        string           `json:"model,omitempty"`
	InputTokens  int              `json:"inputTokens,omitempty"`
	OutputTokens int              `json:"outputTokens,omitempty"`
	CheckpointID string           `json:"checkpointId,omitempty"`
	CWD          string           `json:"cwd,omitempty"`
	ElapsedMs    int64            `json:"elapsedMs,omitempty"`
	Aborted      bool             `json:"aborted,omitempty"`
	Error        string           `json:"error,omitempty"`
	Timestamp    string           `json:"timestamp"`
}

// DirectLocalDBSummary summarizes the local persisted WebLLM truth database
// (`~/.webllm-local-agent/webllm-db/`) for a direct session so clients can display
// real synchronization and auto-recovery telemetry.
type DirectLocalDBSummary struct {
	SessionID          string `json:"sessionId,omitempty"`
	AccountID          string `json:"accountId,omitempty"`
	AuthUser           int    `json:"authUser"`
	HasAuthUser        bool   `json:"hasAuthUser,omitempty"`
	CloudURL           string `json:"cloudUrl,omitempty"`
	CloudChatID        string `json:"cloudChatId,omitempty"`
	MessageCount       int    `json:"messageCount"`
	TotalChars         int    `json:"totalChars"`
	EstimatedTokens    int    `json:"estimatedTokens"`
	SyncStatus         string `json:"syncStatus"` // "synced" | "drift_detected" | "recovered" | "local_only"
	RecoveryCount      int    `json:"recoveryCount"`
	LastRecoveryReason string `json:"lastRecoveryReason,omitempty"`
	LastRecoveryAt     string `json:"lastRecoveryAt,omitempty"`
	LastVerifiedAt     string `json:"lastVerifiedAt,omitempty"`
}

// DirectSession summarizes one 1v1 agent conversation slot bound to (room, actor).
type DirectSession struct {
	Key                      string                `json:"key"`
	Room                     string                `json:"room"`
	RoomTitle                string                `json:"roomTitle,omitempty"`
	Actor                    string                `json:"actor"`
	Title                    string                `json:"title,omitempty"`
	Rev                      int64                 `json:"rev,omitempty"`
	Backend                  string                `json:"backend"`
	Model                    string                `json:"model,omitempty"`
	AvatarURL                string                `json:"avatarUrl,omitempty"`
	CWD                      string                `json:"cwd,omitempty"`
	Mode                     string                `json:"mode,omitempty"` // "ssh" (default for webllm) | "sandbox"
	ShellKind                string                `json:"shellKind,omitempty"`
	SessionID                string                `json:"sessionId,omitempty"`
	WorkerSlot               string                `json:"workerSlot,omitempty"` // Stable WebLLM Chrome worker slot across renames
	Bootstrapped             bool                  `json:"bootstrapped"`
	BootstrapChars           int                   `json:"bootstrapChars,omitempty"`
	BootstrapTokens          int                   `json:"bootstrapTokens,omitempty"`
	InjectedSources          []string              `json:"injectedSources,omitempty"`
	PendingRenameNotice      string                `json:"pendingRenameNotice,omitempty"`
	PendingCompactionSummary string                `json:"pendingCompactionSummary,omitempty"`
	CompactionSummary        string                `json:"compactionSummary,omitempty"`
	CompactedBeforeSeq       int                   `json:"compactedBeforeSeq,omitempty"`
	CustomContextLimit       int                   `json:"customContextLimit,omitempty"`
	CompactionCount          int                   `json:"compactionCount,omitempty"`
	LastCompactionPath       string                `json:"lastCompactionPath,omitempty"`
	LocalDB                  *DirectLocalDBSummary `json:"localDb,omitempty"`
	OnlineStatus             string                `json:"onlineStatus,omitempty"` // "working" | "listening" | "direct-ready" | "online" | "passive" | "offline"
	ContextChars             int                   `json:"contextChars"`
	EstimatedTokens          int                   `json:"estimatedTokens"`
	ContextLimit             int                   `json:"contextLimit"`
	AutoCompactThreshold     int                   `json:"autoCompactThreshold,omitempty"`
	Running                  bool                  `json:"running"`
	Compacting               bool                  `json:"compacting,omitempty"`
	Turns                    int                   `json:"turns"`
	MessageCount             int                   `json:"messageCount"`
	LastMessage              string                `json:"lastMessage,omitempty"`
	UpdatedAt                string                `json:"updatedAt,omitempty"`
	Pinned                   bool                  `json:"pinned,omitempty"`
	PinnedAt                 string                `json:"pinnedAt,omitempty"`
	LastReadSeq              int                   `json:"lastReadSeq,omitempty"`
	UnreadCount              int                   `json:"unreadCount,omitempty"`
	SeatState                string                `json:"seatState,omitempty"`
	IsLeader                 bool                  `json:"isLeader,omitempty"`
}

// DirectSessionsResponse is served by GET /api/direct/sessions.
type DirectSessionsResponse struct {
	Sessions []DirectSession `json:"sessions"`
	Config   struct {
		DataDir              string `json:"dataDir"`
		ConferenceAgentsPath string `json:"conferenceAgentsPath"`
		WebLLMAgentsPath     string `json:"webLLMAgentsPath"`
	} `json:"config"`
}

// DirectHistoryResponse is served by GET /api/direct/history.
type DirectHistoryResponse struct {
	Session   DirectSession   `json:"session"`
	Messages  []DirectMessage `json:"messages"`
	LiveSteps []DirectStep    `json:"liveSteps,omitempty"`
	LiveDelta string          `json:"liveDelta,omitempty"`
}

// DirectSendRequest triggers one 1v1 turn with any connected CLI agent or WebLLM.
type DirectSendRequest struct {
	Room           string           `json:"room,omitempty"`
	Actor          string           `json:"actor"`
	Message        string           `json:"message"`
	Attachments    []string         `json:"attachments,omitempty"`
	ReplyTo        *MessageReplyRef `json:"replyTo,omitempty"`
	Backend        string           `json:"backend,omitempty"`
	Title          string           `json:"title,omitempty"`
	CWD            string           `json:"cwd,omitempty"`
	CallerCWD      string           `json:"callerCwd,omitempty"`
	Mode           string           `json:"mode,omitempty"` // "ssh" | "sandbox"
	Model          string           `json:"model,omitempty"`
	AccountID      string           `json:"accountId,omitempty"`
	Clean          bool             `json:"clean,omitempty"`
	WithAgents     *bool            `json:"withAgents,omitempty"`
	CallerActor    string           `json:"callerActor,omitempty"`
	NewSession     bool             `json:"newSession,omitempty"`
	Ephemeral      bool             `json:"ephemeral,omitempty"`
	PostToRoom     bool             `json:"postToRoom,omitempty"`
	MirrorSummary  bool             `json:"mirrorSummary,omitempty"`
	Wait           bool             `json:"wait,omitempty"`
	MaxTurns       int              `json:"maxTurns,omitempty"`
	StepTimeoutSec int              `json:"stepTimeoutSec,omitempty"`
	IdleTimeoutSec int              `json:"idleTimeoutSec,omitempty"`
	RestrictRoot   bool             `json:"restrictRoot,omitempty"`
	TranscodeAudio string           `json:"transcodeAudio,omitempty"`
}

// DirectSendResponse returns immediately (async UI) or after completion (wait=true CLI).
type DirectSendResponse struct {
	Session   DirectSession  `json:"session"`
	UserMsg   DirectMessage  `json:"userMessage"`
	Assistant *DirectMessage `json:"assistantMessage,omitempty"`
	Queued    bool           `json:"queued,omitempty"`
	Aborted   bool           `json:"aborted,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// DirectAbortRequest cancels an active 1v1 turn.
type DirectAbortRequest struct {
	Room  string `json:"room,omitempty"`
	Actor string `json:"actor"`
}

// DirectAbortResponse confirms cancellation.
type DirectAbortResponse struct {
	Room    string `json:"room"`
	Actor   string `json:"actor"`
	Aborted bool   `json:"aborted"`
	Message string `json:"message,omitempty"`
}

// DirectCommandRequest executes a Pi-style slash command (/clear, /compact, /cwd, /mode, /backend, /export, /abort, /help).
type DirectCommandRequest struct {
	Room    string `json:"room,omitempty"`
	Actor   string `json:"actor"`
	Command string `json:"command"`
}

// DirectCommandResponse reports the slash command effect.
type DirectCommandResponse struct {
	OK        bool          `json:"ok"`
	Command   string        `json:"command"`
	Output    string        `json:"output"`
	Markdown  string        `json:"markdown,omitempty"`
	LocalOnly bool          `json:"localOnly,omitempty"`
	Session   DirectSession `json:"session"`
}

// DirectStreamEvent is streamed over GET /api/direct/stream (SSE).
type DirectStreamEvent struct {
	Type     string         `json:"type"` // "session" | "message" | "step" | "delta" | "done" | "error" | "cleared" | "approval_requested" | "approval_resolved"
	Key      string         `json:"key"`
	Session  *DirectSession `json:"session,omitempty"`
	Message  *DirectMessage `json:"message,omitempty"`
	Step     *DirectStep    `json:"step,omitempty"`
	Approval any            `json:"approval,omitempty"`
	Delta    string         `json:"delta,omitempty"`
	Error    string         `json:"error,omitempty"`
}

// DirectArchiveEntry represents one archived 1v1 conversation grouped under a project.
type DirectArchiveEntry struct {
	ID           string `json:"id"`
	Project      string `json:"project"`
	ProjectLabel string `json:"projectLabel"`
	Room         string `json:"room"`
	Actor        string `json:"actor"`
	Backend      string `json:"backend"`
	Title        string `json:"title,omitempty"`
	CWD          string `json:"cwd,omitempty"`
	Turns        int    `json:"turns"`
	MessageCount int    `json:"messageCount"`
	LastMessage  string `json:"lastMessage,omitempty"`
	Reason       string `json:"reason,omitempty"`
	ArchivedAt   string `json:"archivedAt"`
	Path         string `json:"path,omitempty"`
}

// DirectArchiveGroup groups archived direct conversations by project.
type DirectArchiveGroup struct {
	Project      string               `json:"project"`
	ProjectLabel string               `json:"projectLabel"`
	Count        int                  `json:"count"`
	Items        []DirectArchiveEntry `json:"items"`
}

// DirectArchivesResponse is served by GET /api/direct/archives.
type DirectArchivesResponse struct {
	Groups []DirectArchiveGroup `json:"groups"`
	Total  int                  `json:"total"`
}

// DirectRenameRequest renames an agent without mutating prior context (cache-safe).
type DirectRenameRequest struct {
	Room     string `json:"room,omitempty"`
	OldActor string `json:"oldActor"`
	NewActor string `json:"newActor"`
}

// DirectRetractRequest retracts a single message (when MessageID is set) or undoes the latest turn in a 1v1 session.
type DirectRetractRequest struct {
	Room      string `json:"room,omitempty"`
	Actor     string `json:"actor"`
	MessageID string `json:"messageId,omitempty"`
}

// DirectPinRequest pins or unpins a 1v1 direct session.
type DirectPinRequest struct {
	Room   string `json:"room,omitempty"`
	Actor  string `json:"actor"`
	Pinned bool   `json:"pinned"`
}

// DirectReadRequest advances the read cursor of a 1v1 direct session.
type DirectReadRequest struct {
	Room  string `json:"room,omitempty"`
	Actor string `json:"actor"`
	Seq   int    `json:"seq,omitempty"`
}

// RoomRetractRequest retracts a room collaboration message by sequence number.
type RoomRetractRequest struct {
	RoomID string `json:"roomId"`
	Seq    uint64 `json:"seq"`
	Actor  string `json:"actor,omitempty"`
}

// ChatSearchHit represents one matching message across direct sessions, direct archives, and room logs.
type ChatSearchHit struct {
	Scope     string `json:"scope"` // "direct" | "direct_archive" | "room"
	Room      string `json:"room"`
	RoomTitle string `json:"roomTitle,omitempty"`
	Actor     string `json:"actor,omitempty"`
	Sender    string `json:"sender"`
	Backend   string `json:"backend,omitempty"`
	ArchiveID string `json:"archiveId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Seq       uint64 `json:"seq,omitempty"`
	Excerpt   string `json:"excerpt"`
	Timestamp string `json:"timestamp"`
}

// ChatSearchResponse is served by GET /api/chat/search.
type ChatSearchResponse struct {
	Query   string          `json:"query"`
	Total   int             `json:"total"`
	Results []ChatSearchHit `json:"results"`
}
