package extbridge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"webllm-local-agent/internal/version"
)

// DefaultPort is the fixed loopback port the Chrome extension connects to.
const DefaultPort = 17325

// CloseCodeAuthFailed is the application-level WebSocket close code sent when
// the Chrome extension fails token authentication during handshake.
const CloseCodeAuthFailed uint16 = 4001

const (
	maxRPCTraces          = 200
	maxJobTraces          = 128
	maxQueuedEvents       = 256
	reconnectReplayWindow = 5 * time.Second
)

type pendingCall struct {
	profileID   string
	instanceID  string
	buildID     string
	ch          chan WireMessage
	conn        *wsConn
	wire        []byte
	createdAt   time.Time
	needsReplay bool
	replayed    bool
	replaySafe  bool
}

type queuedEvent struct {
	cb func(EventRecord)
	ev EventRecord
}

// RPCTraceEntry records a sanitized summary of one Bridge.Call RPC invocation
// (zero prompt/message bodies or secrets) inside the bridge's 200-entry ring buffer.
type RPCTraceEntry struct {
	ProfileID  string       `json:"profileId,omitempty"`
	JobID      string       `json:"jobId,omitempty"`
	Turn       int          `json:"turn,omitempty"`
	BuildID    string       `json:"buildId,omitempty"`
	Evidence   *RPCEvidence `json:"evidence,omitempty"`
	ID         string       `json:"id"`
	Method     string       `json:"method"`
	Slot       string       `json:"slot,omitempty"`
	StartedAt  string       `json:"startedAt"`
	LatencyMs  int64        `json:"latencyMs"`
	OK         bool         `json:"ok"`
	ErrorCode  string       `json:"errorCode,omitempty"`
	ErrSummary string       `json:"errSummary,omitempty"`
}

// WireMessage is the JSON envelope exchanged over ws://127.0.0.1:<port>/ws.
type WireMessage struct {
	DeadlineUnixMs    int64           `json:"deadlineUnixMs,omitempty"`
	BuildID           string          `json:"buildId,omitempty"`
	AdapterVersion    string          `json:"adapterVersion,omitempty"`
	BrowserVersion    string          `json:"browserVersion,omitempty"`
	Capabilities      []string        `json:"capabilities,omitempty"`
	Evidence          *RPCEvidence    `json:"evidence,omitempty"`
	Type              string          `json:"type"`
	ID                string          `json:"id,omitempty"`
	Method            string          `json:"method,omitempty"`
	Params            json.RawMessage `json:"params,omitempty"`
	OK                bool            `json:"ok,omitempty"`
	Result            json.RawMessage `json:"result,omitempty"`
	Error             string          `json:"error,omitempty"`
	ErrorCode         string          `json:"errorCode,omitempty"`
	Event             string          `json:"event,omitempty"`
	Payload           json.RawMessage `json:"payload,omitempty"`
	ExtensionID       string          `json:"extensionId,omitempty"`
	Version           string          `json:"version,omitempty"`
	ProfileID         string          `json:"profileId,omitempty"`
	ProfileLabel      string          `json:"profileLabel,omitempty"`
	InstanceID        string          `json:"instanceId,omitempty"`
	AssignedProfileID string          `json:"assignedProfileId,omitempty"`
	Token             string          `json:"token,omitempty"`
	TS                int64           `json:"ts,omitempty"`
}

// EventRecord captures a push event emitted by the Chrome extension.
type EventRecord struct {
	Seq       uint64          `json:"seq"`
	At        time.Time       `json:"at"`
	ProfileID string          `json:"profileId,omitempty"`
	Event     string          `json:"event"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// ConnectedProfile describes one live Chrome profile connected to the extension bridge.
type ConnectedProfile struct {
	BuildVerified  bool     `json:"buildVerified"`
	BuildID        string   `json:"buildId,omitempty"`
	AdapterVersion string   `json:"adapterVersion,omitempty"`
	BrowserVersion string   `json:"browserVersion,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
	ProfileID      string   `json:"profileId"`
	ProfileLabel   string   `json:"profileLabel,omitempty"`
	ExtensionID    string   `json:"extensionId,omitempty"`
	Version        string   `json:"version,omitempty"`
	ConnectedAt    string   `json:"connectedAt,omitempty"`
	LastSeenAt     string   `json:"lastSeenAt,omitempty"`
	Primary        bool     `json:"primary,omitempty"`
}

// Status summarizes the live extension bridge connection.
type Status struct {
	ServerBuildID              string             `json:"serverBuildId,omitempty"`
	ExpectedExtensionBuildID   string             `json:"expectedExtensionBuildId,omitempty"`
	Listening                  bool               `json:"listening"`
	Addr                       string             `json:"addr"`
	Connected                  bool               `json:"connected"`
	AuthEnabled                bool               `json:"authEnabled"`
	LastAuthFailAt             string             `json:"lastAuthFailAt,omitempty"`
	LastAuthFailHint           string             `json:"lastAuthFailHint,omitempty"`
	ExtensionID                string             `json:"extensionId,omitempty"`
	Version                    string             `json:"version,omitempty"`
	ConnectedAt                string             `json:"connectedAt,omitempty"`
	LastSeenAt                 string             `json:"lastSeenAt,omitempty"`
	Profiles                   []ConnectedProfile `json:"profiles,omitempty"`
	LastOriginRejectAt         string             `json:"lastOriginRejectAt,omitempty"`
	LastOriginRejectID         string             `json:"lastOriginRejectId,omitempty"`
	LastOriginRejectHint       string             `json:"lastOriginRejectHint,omitempty"`
	DefaultProfileConflict     bool               `json:"defaultProfileConflict,omitempty"`
	DefaultProfileConflictHint string             `json:"defaultProfileConflictHint,omitempty"`
	PortConflict               bool               `json:"portConflict,omitempty"`
	PreferredPort              int                `json:"preferredPort,omitempty"`
	ConflictHint               string             `json:"conflictHint,omitempty"`
	RecentEvents               []EventRecord      `json:"recentEvents,omitempty"`
}

// RPCError carries a structured error returned by the Chrome extension.
type RPCError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *RPCError) Error() string {
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

// IsRetryableRPCError reports whether err is a transient bridge/transport RPC error
// that callers can safely retry after reconnection.
func IsRetryableRPCError(err error) bool {
	var re *RPCError
	if errors.As(err, &re) {
		if re.Retryable {
			return true
		}
		return isRetryableErrorCode(re.Code)
	}
	return false
}

func isRetryableErrorCode(code string) bool {
	switch code {
	case "EXT_RECONNECTED", "EXT_DISCONNECTED", "EXT_WRITE_FAILED", "EXT_NOT_CONNECTED":
		return true
	default:
		return false
	}
}

func isReentrantRPCMethod(method string, params json.RawMessage) bool {
	switch method {
	case "worker.poll", "worker.contractProbe":
		var flags struct {
			ReadOnly  bool `json:"readOnly"`
			Activate  bool `json:"activate"`
			EmitAlert bool `json:"emitAlert"`
		}
		if json.Unmarshal(params, &flags) != nil {
			return false
		}
		if method == "worker.poll" {
			return flags.ReadOnly && !flags.Activate
		}
		return !flags.EmitAlert
	case "ping", "windows.summary", "worker.inspect", "worker.listArtifacts":
		return true
	default:
		return false
	}
}

type extClient struct {
	buildID        string
	adapterVersion string
	browserVersion string
	capabilities   []string
	conn           *wsConn
	profileID      string
	profileLabel   string
	instanceID     string
	extensionID    string
	version        string
	origin         string
	connectedAt    time.Time
	lastSeenAt     time.Time
}

// Bridge manages loopback WebSocket connections from one or more WebNeon Chrome profile extensions.
type Bridge struct {
	listener net.Listener
	httpSrv  *http.Server

	allowAnyOrigin bool // only enabled by unit tests
	allowedExtIDs  map[string]bool
	authToken      string
	readTimeout    time.Duration
	writeTimeout   time.Duration

	mu                   sync.Mutex
	closed               bool
	conn                 *wsConn // primary/default active connection for legacy callers
	clients              map[*wsConn]*extClient
	byProfile            map[string]*extClient
	pinnedOrigin         string
	preferredExtIDs      map[string]bool
	extensionID          string
	version              string
	connectedAt          time.Time
	lastSeenAt           time.Time
	lastAuthFailAt       time.Time
	lastAuthFailHint     string
	lastOriginRejectAt   time.Time
	lastOriginRejectID   string
	lastOriginRejectHint string
	portConflict         bool
	preferredPort        int
	conflictHint         string
	defaultEvictAt       []time.Time
	defaultConflict      time.Time
	pending              map[string]*pendingCall
	events               []EventRecord
	eventSeq             uint64
	onEvent              func(EventRecord)
	eventQueue           []queuedEvent
	eventNotify          chan struct{}
	eventStop            chan struct{}
	traces               [maxRPCTraces]RPCTraceEntry
	traceHead            int
	traceCount           int
	jobTraces            []RPCTraceEntry
	reqSeq               atomic.Uint64
}

// OnEvent registers an optional callback invoked asynchronously in arrival order
// whenever a push event is recorded (e.g. account.discovered emitted by the Chrome
// MV3 extension). Callbacks run on a dedicated dispatcher goroutine so slow handlers
// or nested Bridge.Call invocations never block the WebSocket read loop.
func (b *Bridge) OnEvent(fn func(EventRecord)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.onEvent = fn
	b.mu.Unlock()
}

// ResetPinnedOrigin clears the pinned extension origin and disconnects any currently
// attached clients so a newly loaded or relocated extension can immediately connect.
func (b *Bridge) ResetPinnedOrigin() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.pinnedOrigin = ""
	b.lastOriginRejectAt = time.Time{}
	b.lastOriginRejectID = ""
	b.lastOriginRejectHint = ""
	var toClose []*wsConn
	for c := range b.clients {
		toClose = append(toClose, c)
		delete(b.clients, c)
	}
	b.byProfile = make(map[string]*extClient)
	b.conn = nil
	b.extensionID = ""
	b.version = ""
	for _, c := range toClose {
		b.failPendingForConnLocked(c, "EXT_ORIGIN_RESET", "pinned extension origin was reset")
	}
	b.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

// SetPreferredExtensionIDs registers the expected local unpacked extension IDs for
// WebNeon. If a foreign/legacy extension (such as another app sharing port
// 17325) happened to connect first and pin the bridge, a genuine preferred extension
// will cleanly displace it on handshake and take over pinnedOrigin.
func (b *Bridge) SetPreferredExtensionIDs(ids []string) {
	if b == nil {
		return
	}
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		trimmed := strings.ToLower(strings.TrimSpace(id))
		if trimmed != "" {
			m[trimmed] = true
		}
	}
	b.mu.Lock()
	b.preferredExtIDs = m
	b.mu.Unlock()
}

func (b *Bridge) isPreferredExtIDLocked(extID string) bool {
	if len(b.preferredExtIDs) == 0 {
		return false
	}
	return b.preferredExtIDs[strings.ToLower(strings.TrimSpace(extID))]
}

func extractExtIDFromOrigin(origin string) string {
	id, _, ok := parseExtensionOrigin(origin)
	if !ok {
		return ""
	}
	return strings.ToLower(id)
}

func sanitizeAutoProfileID(raw string) string {
	var b strings.Builder
	b.WriteString("auto-")
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			if b.Len() >= 32 {
				break
			}
		}
	}
	if b.Len() <= len("auto-") {
		b.WriteString(fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffff))
	}
	return b.String()
}

// SetAuthToken updates the expected Chrome extension auth token at runtime in a
// concurrency-safe manner. Passing an empty string disables token authentication.
func (b *Bridge) SetAuthToken(token string) {
	if b == nil {
		return
	}
	trimmed := strings.TrimSpace(token)
	b.mu.Lock()
	b.authToken = trimmed
	if trimmed == "" {
		b.lastAuthFailAt = time.Time{}
		b.lastAuthFailHint = ""
	}
	b.mu.Unlock()
}

// AuthTokenEnabled reports whether token authentication is currently enabled.
func (b *Bridge) AuthTokenEnabled() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.authToken != ""
}

// AuthToken returns the currently configured auth token.
func (b *Bridge) AuthToken() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.authToken
}

func (b *Bridge) recordAuthFailure(hint string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lastAuthFailAt = time.Now().UTC()
	b.lastAuthFailHint = strings.TrimSpace(hint)
	b.mu.Unlock()
}

func parseAllowedExtIDs(raw string) map[string]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(p, "chrome-extension://")
		p = strings.TrimPrefix(p, "extension://")
		p = strings.TrimSuffix(p, "/")
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			out[p] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Listen starts a loopback-only WebSocket server on addr (e.g. "127.0.0.1:17325").
func Listen(addr string) (*Bridge, error) {
	if strings.TrimSpace(addr) == "" {
		addr = fmt.Sprintf("127.0.0.1:%d", DefaultPort)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("extbridge listen %s: %w", addr, err)
	}
	b := &Bridge{
		listener:      ln,
		allowedExtIDs: parseAllowedExtIDs(os.Getenv("WLA_EXT_ID")),
		authToken:     strings.TrimSpace(os.Getenv("WLA_EXT_TOKEN")),
		readTimeout:   defaultReadTimeout,
		writeTimeout:  defaultWriteTimeout,
		clients:       make(map[*wsConn]*extClient),
		byProfile:     make(map[string]*extClient),
		pending:       make(map[string]*pendingCall),
		eventNotify:   make(chan struct{}, 1),
		eventStop:     make(chan struct{}),
	}
	go b.eventDispatchLoop()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", b.handleWS)
	mux.HandleFunc("/health", b.handleHealth)
	b.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = b.httpSrv.Serve(ln)
	}()
	return b, nil
}

func (b *Bridge) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackHost(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(b.healthStatus())
}

// healthStatus returns a sanitized Status snapshot suitable for the
// unauthenticated loopback /health endpoint (omits raw event payloads so no
// local file paths or message bodies are exposed).
func (b *Bridge) healthStatus() Status {
	st := b.Status()
	if len(st.RecentEvents) > 0 {
		const maxHealthEvents = 16
		src := st.RecentEvents
		if len(src) > maxHealthEvents {
			src = src[len(src)-maxHealthEvents:]
		}
		sanitized := make([]EventRecord, len(src))
		for i, ev := range src {
			sanitized[i] = EventRecord{
				Seq:   ev.Seq,
				At:    ev.At,
				Event: ev.Event,
			}
		}
		st.RecentEvents = sanitized
	}
	return st
}

// Addr returns the actual bound host:port.
func (b *Bridge) Addr() string {
	if b == nil || b.listener == nil {
		return ""
	}
	return b.listener.Addr().String()
}

// Close stops the server and drops all active extension connections.
func (b *Bridge) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	connsToClose := make([]*wsConn, 0, len(b.clients)+1)
	for c := range b.clients {
		connsToClose = append(connsToClose, c)
	}
	if b.conn != nil {
		if _, exists := b.clients[b.conn]; !exists {
			connsToClose = append(connsToClose, b.conn)
		}
	}
	b.conn = nil
	b.clients = make(map[*wsConn]*extClient)
	b.byProfile = make(map[string]*extClient)
	b.pinnedOrigin = ""
	if !b.closed {
		b.closed = true
		if b.eventStop != nil {
			close(b.eventStop)
		}
	}
	b.eventQueue = nil
	b.failAllPendingLocked("BRIDGE_CLOSED", "extension bridge closed")
	b.mu.Unlock()
	for _, c := range connsToClose {
		_ = c.Close()
	}
	if b.httpSrv != nil {
		return b.httpSrv.Shutdown(ctx)
	}
	return nil
}

// SetPortConflict records that the preferred fixed extension port was occupied
// and the bridge fell back to an ephemeral loopback port.
func (b *Bridge) SetPortConflict(preferredPort int, hint string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.portConflict = true
	b.preferredPort = preferredPort
	b.conflictHint = strings.TrimSpace(hint)
	b.mu.Unlock()
}

// Status returns a thread-safe snapshot of bridge connectivity.
func (b *Bridge) Status() Status {
	if b == nil {
		return Status{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	connected := !b.closed && (b.conn != nil || len(b.clients) > 0)
	st := Status{
		ServerBuildID:            version.SourceBuild,
		ExpectedExtensionBuildID: version.ExtensionBuild,
		Listening:                !b.closed && b.listener != nil,
		Addr:                     b.Addr(),
		Connected:                connected,
		AuthEnabled:              b.authToken != "",
		LastAuthFailHint:         b.lastAuthFailHint,
		ExtensionID:              b.extensionID,
		Version:                  b.version,
		PortConflict:             b.portConflict,
		PreferredPort:            b.preferredPort,
		ConflictHint:             b.conflictHint,
	}
	if !b.lastAuthFailAt.IsZero() {
		st.LastAuthFailAt = b.lastAuthFailAt.UTC().Format(time.RFC3339)
	}
	if !b.connectedAt.IsZero() {
		st.ConnectedAt = b.connectedAt.UTC().Format(time.RFC3339)
	}
	if !b.lastSeenAt.IsZero() {
		st.LastSeenAt = b.lastSeenAt.UTC().Format(time.RFC3339)
	}
	if !b.lastOriginRejectAt.IsZero() && time.Since(b.lastOriginRejectAt) <= 5*time.Minute {
		st.LastOriginRejectAt = b.lastOriginRejectAt.UTC().Format(time.RFC3339)
		st.LastOriginRejectID = b.lastOriginRejectID
		st.LastOriginRejectHint = b.lastOriginRejectHint
	}
	if !b.defaultConflict.IsZero() && time.Since(b.defaultConflict) <= 45*time.Second {
		st.DefaultProfileConflict = true
		st.DefaultProfileConflictHint = "Multiple Chrome profiles are competing for the 'default' bridge slot. Open your healthy Chrome profile from the Accounts page (auto-assigns a unique Profile ID), or set a Profile ID in the extension popup -> Advanced, or disable the extension in the unused Chrome profile."
	}
	if len(b.clients) > 0 {
		profiles := make([]ConnectedProfile, 0, len(b.clients))
		for c, cli := range b.clients {
			if cli == nil || strings.HasPrefix(cli.profileID, "_pending_") {
				continue
			}
			cp := ConnectedProfile{
				BuildVerified:  cli.buildID != "" && cli.buildID == version.ExtensionBuild && cli.version == version.ExpectedExtensionVersion,
				BuildID:        cli.buildID,
				AdapterVersion: cli.adapterVersion,
				BrowserVersion: cli.browserVersion,
				Capabilities:   append([]string(nil), cli.capabilities...),
				ProfileID:      cli.profileID,
				ProfileLabel:   cli.profileLabel,
				ExtensionID:    cli.extensionID,
				Version:        cli.version,
				Primary:        c == b.conn,
			}
			if !cli.connectedAt.IsZero() {
				cp.ConnectedAt = cli.connectedAt.UTC().Format(time.RFC3339)
			}
			if !cli.lastSeenAt.IsZero() {
				cp.LastSeenAt = cli.lastSeenAt.UTC().Format(time.RFC3339)
			}
			profiles = append(profiles, cp)
		}
		sort.Slice(profiles, func(i, j int) bool {
			if profiles[i].Primary != profiles[j].Primary {
				return profiles[i].Primary
			}
			return profiles[i].ProfileID < profiles[j].ProfileID
		})
		st.Profiles = profiles
	}
	if len(b.events) > 0 {
		st.RecentEvents = make([]EventRecord, len(b.events))
		copy(st.RecentEvents, b.events)
	}
	return st
}

// RecentTraces returns up to limit recent sanitized RPC trace entries in chronological
// order (oldest to newest). Pass limit <= 0 to return all buffered entries (max 200).
func (b *Bridge) RecentTraces(limit int) []RPCTraceEntry {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.recentTracesLocked(limit)
}

// DiagnosticTraces takes both snapshots at the same point in the RPC stream.
func (b *Bridge) DiagnosticTraces(limit int) (recent, jobs []RPCTraceEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.recentTracesLocked(limit), append([]RPCTraceEntry(nil), b.jobTraces...)
}

func (b *Bridge) recentTracesLocked(limit int) []RPCTraceEntry {
	if b.traceCount == 0 {
		return nil
	}
	n := b.traceCount
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]RPCTraceEntry, n)
	// Oldest entry sits at (traceHead - traceCount + maxRPCTraces) % maxRPCTraces.
	// When taking the last n entries, skip (traceCount - n) oldest entries.
	start := (b.traceHead - n + maxRPCTraces) % maxRPCTraces
	for i := 0; i < n; i++ {
		out[i] = b.traces[(start+i)%maxRPCTraces]
	}
	return out
}

func (b *Bridge) recordTrace(entry RPCTraceEntry) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.traces[b.traceHead] = entry
	b.traceHead = (b.traceHead + 1) % maxRPCTraces
	if b.traceCount < maxRPCTraces {
		b.traceCount++
	}
	if b.keepJobTraceLocked(entry) {
		if len(b.jobTraces) == maxJobTraces {
			copy(b.jobTraces, b.jobTraces[1:])
			b.jobTraces = b.jobTraces[:maxJobTraces-1]
		}
		b.jobTraces = append(b.jobTraces, entry)
	}
	b.mu.Unlock()
}

func (b *Bridge) keepJobTraceLocked(entry RPCTraceEntry) bool {
	if entry.JobID == "" || entry.ID == "" || entry.Slot == "" {
		return false
	}
	switch entry.Method {
	case "worker.open", "worker.prepareNeon", "worker.edgeRender", "worker.uploadFile", "worker.send", "worker.close", "worker.stop":
		return true
	case "worker.poll":
	default:
		return false
	}
	// A pre-send poll may already carry the next turn number and the previous reply.
	p := entry.Evidence
	if !entry.OK || entry.Turn < 1 || p == nil || !p.ResponseBound || p.ReplyChars <= 0 || p.UserCount <= 0 ||
		p.ResponseCount != p.UserCount || p.Generation <= 0 || p.TabID <= 0 || p.WindowID <= 0 {
		return false
	}
	samples := 0
	for i := len(b.jobTraces) - 1; i >= 0; i-- {
		t := b.jobTraces[i]
		if t.JobID != entry.JobID {
			continue
		}
		if t.Slot != entry.Slot || t.ProfileID != entry.ProfileID || t.BuildID != entry.BuildID || t.Turn != entry.Turn {
			return false
		}
		switch t.Method {
		case "worker.poll":
			samples++
			if samples >= 2 {
				return false
			}
		case "worker.send":
			s := t.Evidence
			return t.OK && s != nil && s.Accepted && s.AfterQueries == p.UserCount &&
				s.Generation == p.Generation && s.TabID == p.TabID && s.WindowID == p.WindowID
		default:
			return false
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int, ellipsis string) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	ellipsisRunes := utf8.RuneCountInString(ellipsis)
	keep := maxRunes - ellipsisRunes
	if keep <= 0 {
		keep = maxRunes
		ellipsis = ""
	}
	count := 0
	for idx := range s {
		if count == keep {
			return s[:idx] + ellipsis
		}
		count++
	}
	return s
}

func extractTraceSlot(rawParams json.RawMessage) string {
	slot, _ := extractTraceMeta(rawParams)
	return slot
}

func extractTraceMeta(rawParams json.RawMessage) (slot string, profileID string) {
	if len(rawParams) == 0 {
		return "", ""
	}
	var meta struct {
		Slot      string `json:"slot"`
		ProfileID string `json:"profileId"`
	}
	if json.Unmarshal(rawParams, &meta) != nil {
		return "", ""
	}
	return truncateRunes(strings.TrimSpace(meta.Slot), 96, ""), strings.TrimSpace(meta.ProfileID)
}

func sanitizeTraceErrSummary(err error) (code string, summary string) {
	if err == nil {
		return "", ""
	}
	var re *RPCError
	if errors.As(err, &re) {
		code = re.Code
		summary = re.Message
	} else {
		summary = err.Error()
	}
	summary = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(summary, "\r", " "), "\n", " "))
	summary = truncateRunes(summary, 160, "...")
	return code, summary
}

// Call invokes an RPC method on the connected Chrome extension (or on the specific profile
// identified by params.profileId when present) and waits for its response.
func (b *Bridge) Call(ctx context.Context, method string, params any) (resPayload json.RawMessage, callErr error) {
	return b.callInternal(ctx, "", method, params)
}

// CallProfile invokes an RPC method strictly against the connected Chrome profile identified by profileID.
// Unscoped worker operations require the default profile, never another primary connection.
func (b *Bridge) CallProfile(ctx context.Context, profileID, method string, params any) (resPayload json.RawMessage, callErr error) {
	return b.callInternal(ctx, strings.TrimSpace(profileID), method, params)
}

func (b *Bridge) callInternal(ctx context.Context, explicitProfileID, method string, params any) (resPayload json.RawMessage, callErr error) {
	if b == nil {
		return nil, &RPCError{Code: "EXT_BRIDGE_UNAVAILABLE", Message: "extension bridge not started"}
	}
	startedAt := time.Now()
	method = strings.TrimSpace(method)
	traceID := ""
	traceSlot := ""
	targetProfile := strings.TrimSpace(explicitProfileID)
	var buildID string
	var evidence *RPCEvidence
	jobID, _ := ctx.Value(jobIDKey{}).(string)
	turn, _ := ctx.Value(turnKey{}).(int)
	defer func() {
		errCode, errSummary := sanitizeTraceErrSummary(callErr)
		if method == "worker.prepareNeon" && errCode == "EXT_RPC_ERROR" &&
			(strings.Contains(strings.ToLower(errSummary), "showing error page") || strings.Contains(strings.ToLower(errSummary), "chrome-error://")) {
			errCode = "BROWSER_ERROR_PAGE"
		}
		if strings.HasPrefix(method, "worker.") || strings.HasPrefix(method, "accounts.") {
			errSummary = ""
		}
		b.recordTrace(RPCTraceEntry{
			ProfileID:  targetProfile,
			JobID:      jobID,
			Turn:       turn,
			BuildID:    buildID,
			Evidence:   evidence,
			ID:         traceID,
			Method:     method,
			Slot:       traceSlot,
			StartedAt:  startedAt.UTC().Format(time.RFC3339Nano),
			LatencyMs:  time.Since(startedAt).Milliseconds(),
			OK:         callErr == nil,
			ErrorCode:  errCode,
			ErrSummary: errSummary,
		})
	}()

	if method == "" {
		return nil, &RPCError{Code: "INVALID_METHOD", Message: "rpc method is required"}
	}
	var rawParams json.RawMessage
	if params != nil {
		data, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("marshal params: %w", err)
		}
		rawParams = data
		var paramProfile string
		traceSlot, paramProfile = extractTraceMeta(rawParams)
		if targetProfile != "" && paramProfile != "" && paramProfile != targetProfile {
			return nil, &RPCError{Code: "EXT_PROFILE_CHANGED", Message: "conflicting RPC profile bindings"}
		}
		if targetProfile == "" {
			targetProfile = paramProfile
		}
	}

	workerCall := strings.HasPrefix(method, "worker.")
	if workerCall && targetProfile == "" {
		targetProfile = "default"
	}
	var deadlineMs int64
	if deadline, ok := ctx.Deadline(); ok {
		deadlineMs = deadline.UnixMilli()
	}
	id := fmt.Sprintf("r-%d", b.reqSeq.Add(1))
	traceID = id
	wire, err := json.Marshal(WireMessage{
		DeadlineUnixMs: deadlineMs,
		ProfileID:      targetProfile,
		Type:           "req",
		ID:             id,
		Method:         method,
		Params:         rawParams,
		TS:             time.Now().UnixMilli(),
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan WireMessage, 1)
	replaySafe := isReentrantRPCMethod(method, rawParams)

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, &RPCError{Code: "BRIDGE_CLOSED", Message: "extension bridge closed"}
	}
	var conn *wsConn
	if workerCall && targetProfile == "default" && !b.defaultConflict.IsZero() && time.Since(b.defaultConflict) <= 45*time.Second {
		b.mu.Unlock()
		return nil, &RPCError{Code: "EXT_PROFILE_CHANGED", Message: "default profile ownership is contested"}
	}
	if targetProfile != "" {
		if cli, ok := b.byProfile[targetProfile]; ok && cli != nil {
			conn = cli.conn
		} else {
			disconnected := len(b.byProfile) == 0
			b.mu.Unlock()
			if disconnected && explicitProfileID == "" && workerCall && targetProfile == "default" {
				return nil, &RPCError{Code: "EXT_NOT_CONNECTED", Message: "extension bridge not connected", Retryable: true}
			}
			return nil, &RPCError{
				Code:      "EXT_PROFILE_NOT_CONNECTED",
				Message:   fmt.Sprintf("Chrome profile %q is not connected; open Chrome profile %q and ensure the WebNeon extension is loaded & reloaded", targetProfile, targetProfile),
				Retryable: true,
			}
		}
	} else {
		conn = b.conn
		if cli := b.clients[conn]; cli != nil && strings.HasPrefix(cli.profileID, "_pending_") {
			conn = nil
		}
		if conn == nil {
			for c, cli := range b.clients {
				if cli == nil || strings.HasPrefix(cli.profileID, "_pending_") {
					continue
				}
				conn = c
				break
			}
		}
	}
	if conn == nil {
		b.mu.Unlock()
		return nil, &RPCError{Code: "EXT_NOT_CONNECTED", Message: "WebNeon Chrome extension is not connected", Retryable: true}
	}
	var instanceID string
	if cli := b.clients[conn]; cli != nil {
		targetProfile, instanceID, buildID = cli.profileID, cli.instanceID, cli.buildID
	}
	b.pending[id] = &pendingCall{
		profileID: targetProfile, instanceID: instanceID, buildID: buildID,
		ch:         ch,
		conn:       conn,
		replaySafe: replaySafe,
		wire:       wire,
		createdAt:  time.Now(),
	}
	b.mu.Unlock()

	cleanup := func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}

	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, &RPCError{Code: "EXT_TIMEOUT", Message: err.Error()}
	}
	if err := conn.WriteText(wire); err != nil {
		cleanup()
		return nil, deliveryError(method, "EXT_WRITE_FAILED", err.Error())
	}

	select {
	case res := <-ch:
		evidence = res.Evidence
		if evidence != nil {
			evidence.sanitize()
			if method == "worker.close" {
				var release struct {
					Closed          bool
					TabID, WindowID int
				}
				evidence.Closed = res.OK && json.Unmarshal(res.Result, &release) == nil && release.Closed &&
					release.TabID > 0 && release.TabID == evidence.TabID && release.WindowID > 0 && release.WindowID == evidence.WindowID
			}
		}
		if !res.OK {
			code := res.ErrorCode
			if code == "" {
				code = "EXT_RPC_ERROR"
			}
			return nil, deliveryError(method, code, res.Error)
		}
		return res.Result, nil
	case <-ctx.Done():
		cleanup()
		return nil, deliveryError(method, "EXT_TIMEOUT", ctx.Err().Error())
	}
}

func isLoopbackHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return false
	}
	h := host
	if splitHost, _, err := net.SplitHostPort(host); err == nil {
		h = splitHost
	} else {
		h = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	switch strings.ToLower(strings.TrimSpace(h)) {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

func parseExtensionOrigin(origin string) (extID, normalized string, ok bool) {
	origin = strings.TrimSpace(origin)
	if !strings.HasPrefix(origin, "chrome-extension://") && !strings.HasPrefix(origin, "extension://") {
		return "", "", false
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return "", "", false
	}
	id := u.Hostname()
	if len(id) < 8 || len(id) > 64 {
		return "", "", false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return "", "", false
		}
	}
	lowerID := strings.ToLower(id)
	return id, u.Scheme + "://" + lowerID, true
}

func constantTimeTokenEqual(got, want string) bool {
	if want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func extractRequestToken(r *http.Request) string {
	if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(r.Header.Get("X-WLA-Token")); tok != "" {
		return tok
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

func (b *Bridge) validateOrigin(origin string) (extID, normalized string, ok bool) {
	if b.allowAnyOrigin {
		return "", strings.TrimSpace(origin), true
	}
	id, norm, valid := parseExtensionOrigin(origin)
	if !valid {
		return "", "", false
	}
	if len(b.allowedExtIDs) > 0 && !b.allowedExtIDs[strings.ToLower(id)] {
		return "", "", false
	}
	return id, norm, true
}

func (b *Bridge) isOriginAllowed(origin string) bool {
	_, _, ok := b.validateOrigin(origin)
	return ok
}

func (b *Bridge) handleWS(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackHost(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	extID, normOrigin, ok := b.validateOrigin(r.Header.Get("Origin"))
	if !ok {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}

	expectedToken := b.AuthToken()
	upgradeAuthed := expectedToken == ""
	if expectedToken != "" {
		if reqTok := extractRequestToken(r); reqTok != "" {
			if !constantTimeTokenEqual(reqTok, expectedToken) {
				b.recordAuthFailure("AUTH_FAILED: invalid upgrade token")
				b.recordEvent("bridge.auth_failed", map[string]any{"code": CloseCodeAuthFailed, "reason": "AUTH_FAILED"})
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			upgradeAuthed = true
		}
	}

	// Reject any different extension ID before upgrading so an untrusted local
	// client or rogue extension can never displace an active extension session.
	// Exception: if a foreign/legacy extension (not matching our own local extension IDs)
	// happened to claim port 17325 first, allow a genuine preferred WLA extension to
	// displace it cleanly.
	if !b.allowAnyOrigin {
		b.mu.Lock()
		pinned := b.pinnedOrigin
		pinnedID := extractExtIDFromOrigin(pinned)
		allowCoexist := pinned != "" &&
			!strings.EqualFold(pinned, normOrigin) &&
			b.isPreferredExtIDLocked(extID) &&
			b.isPreferredExtIDLocked(pinnedID)
		allowTakeover := pinned != "" &&
			!strings.EqualFold(pinned, normOrigin) &&
			b.isPreferredExtIDLocked(extID) &&
			!b.isPreferredExtIDLocked(pinnedID)
		if pinned != "" && !strings.EqualFold(pinned, normOrigin) && !allowTakeover && !allowCoexist {
			b.lastOriginRejectAt = time.Now()
			b.lastOriginRejectID = extID
			b.lastOriginRejectHint = fmt.Sprintf("Rejected extension %s (HTTP 403): bridge is currently pinned to %s. Click Reset Pinned Origin or disable the other extension on port 17325.", extID, pinnedID)
			b.mu.Unlock()
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		b.mu.Unlock()
	}

	conn, err := upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	conn.SetWriteTimeout(b.writeTimeout)
	conn.SetReadTimeout(b.readTimeout)

	var firstHello *WireMessage
	if !upgradeAuthed {
		conn.SetReadTimeout(5 * time.Second)
		raw, readErr := conn.ReadText()
		conn.SetReadTimeout(b.readTimeout)
		if readErr != nil {
			b.recordAuthFailure("AUTH_FAILED: handshake timeout or closed before hello")
			b.recordEvent("bridge.auth_failed", map[string]any{"code": CloseCodeAuthFailed, "reason": "AUTH_FAILED"})
			_ = conn.WriteClose(CloseCodeAuthFailed, "AUTH_FAILED")
			_ = conn.Close()
			return
		}
		var msg WireMessage
		// Re-read expected token in case it was updated concurrently during upgrade.
		curToken := b.AuthToken()
		if curToken != "" {
			if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != "hello" || !constantTimeTokenEqual(msg.Token, curToken) {
				b.recordAuthFailure("AUTH_FAILED: invalid or missing extension token")
				b.recordEvent("bridge.auth_failed", map[string]any{"code": CloseCodeAuthFailed, "reason": "AUTH_FAILED"})
				_ = conn.WriteClose(CloseCodeAuthFailed, "AUTH_FAILED")
				_ = conn.Close()
				return
			}
			firstHello = &msg
		} else if err := json.Unmarshal(raw, &msg); err == nil {
			firstHello = &msg
		}
	}

	now := time.Now()
	initProfileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if firstHello != nil && strings.TrimSpace(firstHello.ProfileID) != "" {
		initProfileID = strings.TrimSpace(firstHello.ProfileID)
	}
	if initProfileID == "" {
		initProfileID = "default"
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = conn.Close()
		return
	}
	var displacedConns []*wsConn
	if !b.allowAnyOrigin {
		if b.pinnedOrigin != "" && !strings.EqualFold(b.pinnedOrigin, normOrigin) {
			pinnedID := extractExtIDFromOrigin(b.pinnedOrigin)
			if b.isPreferredExtIDLocked(extID) && b.isPreferredExtIDLocked(pinnedID) {
				// Both origins are verified local WLA extension IDs; allow simultaneous multi-profile connections.
			} else if b.isPreferredExtIDLocked(extID) && !b.isPreferredExtIDLocked(pinnedID) {
				// Genuine WLA extension displacing a foreign/legacy extension on port 17325.
				for c := range b.clients {
					displacedConns = append(displacedConns, c)
					delete(b.clients, c)
					b.failPendingForConnLocked(c, "EXT_DISPLACED", "foreign extension displaced by WebNeon extension")
				}
				b.byProfile = make(map[string]*extClient)
				b.conn = nil
				b.pinnedOrigin = normOrigin
				b.lastOriginRejectAt = time.Time{}
				b.lastOriginRejectID = ""
				b.lastOriginRejectHint = ""
			} else {
				b.lastOriginRejectAt = now
				b.lastOriginRejectID = extID
				b.lastOriginRejectHint = fmt.Sprintf("Rejected extension %s (HTTP 403): bridge is currently pinned to %s. Click Reset Pinned Origin or disable the other extension on port 17325.", extID, pinnedID)
				b.mu.Unlock()
				_ = conn.Close()
				return
			}
		}
		if b.pinnedOrigin == "" {
			b.pinnedOrigin = normOrigin
		}
	}
	if b.clients == nil {
		b.clients = make(map[*wsConn]*extClient)
	}
	if b.byProfile == nil {
		b.byProfile = make(map[string]*extClient)
	}
	var oldConn *wsConn
	provisionalDefault := false
	if prev, exists := b.byProfile[initProfileID]; exists && prev != nil && prev.conn != conn {
		if initProfileID == "default" {
			provisionalDefault = true
			initProfileID = fmt.Sprintf("_pending_%d", b.reqSeq.Add(1))
		} else {
			oldConn = prev.conn
			delete(b.clients, oldConn)
		}
	}
	cli := &extClient{
		conn:        conn,
		profileID:   initProfileID,
		extensionID: extID,
		origin:      normOrigin,
		connectedAt: now,
		lastSeenAt:  now,
	}
	if firstHello != nil && strings.TrimSpace(firstHello.InstanceID) != "" {
		cli.instanceID = strings.TrimSpace(firstHello.InstanceID)
	}
	b.clients[conn] = cli
	b.byProfile[initProfileID] = cli
	if b.conn == nil || b.conn == oldConn || (!provisionalDefault && initProfileID == "default") {
		b.conn = conn
	}
	if extID != "" {
		b.extensionID = extID
	}
	b.connectedAt = now
	b.lastSeenAt = now
	b.lastAuthFailAt = time.Time{}
	b.lastAuthFailHint = ""
	if oldConn != nil {
		b.handlePendingOnReconnectLocked(oldConn, conn, now)
	}
	b.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close()
	}
	for _, dc := range displacedConns {
		_ = dc.Close()
	}

	defer func() {
		b.mu.Lock()
		if cur, ok := b.clients[conn]; ok {
			delete(b.clients, conn)
			if cur != nil && b.byProfile[cur.profileID] == cur {
				delete(b.byProfile, cur.profileID)
			}
		}
		b.failPendingForConnLocked(conn, "EXT_DISCONNECTED", "extension disconnected")
		if b.conn == conn {
			b.conn = nil
			for nextConn := range b.clients {
				b.conn = nextConn
				break
			}
		}
		if len(b.clients) == 0 && b.conn == nil {
			b.pinnedOrigin = ""
		}
		b.mu.Unlock()
		_ = conn.Close()
	}()

	if firstHello != nil {
		b.handleMessage(conn, *firstHello)
	}

	for {
		raw, err := conn.ReadText()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				b.recordEvent("bridge.disconnect", map[string]any{"reason": err.Error()})
			}
			return
		}
		var msg WireMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		b.handleMessage(conn, msg)
	}
}

func (b *Bridge) handleMessage(conn *wsConn, msg WireMessage) {
	now := time.Now()
	switch msg.Type {
	case "hello":
		var replacedConn *wsConn
		var profileID string
		b.mu.Lock()
		cli, ok := b.clients[conn]
		if !ok || cli == nil {
			b.mu.Unlock()
			return
		}
		cli.lastSeenAt = now
		b.lastSeenAt = now
		if msg.ExtensionID != "" {
			cli.extensionID = msg.ExtensionID
			if b.conn == conn {
				b.extensionID = msg.ExtensionID
			}
		}
		cli.buildID = validatedBuildID(msg.BuildID)
		cli.adapterVersion = truncateRunes(msg.AdapterVersion, 48, "")
		cli.browserVersion = truncateRunes(msg.BrowserVersion, 48, "")
		cli.capabilities = append([]string(nil), msg.Capabilities...)
		if msg.Version != "" {
			cli.version = msg.Version
			if b.conn == conn || b.version == "" {
				b.version = msg.Version
			}
		}
		if strings.TrimSpace(msg.ProfileLabel) != "" {
			cli.profileLabel = strings.TrimSpace(msg.ProfileLabel)
		}
		if inst := strings.TrimSpace(msg.InstanceID); inst != "" {
			cli.instanceID = inst
		}
		assignedProfileID := ""
		nextPID := strings.TrimSpace(msg.ProfileID)
		if (nextPID == "" && strings.HasPrefix(cli.profileID, "_pending_")) || nextPID == "default" {
			nextPID = "default"
			if prev := b.byProfile["default"]; prev != nil && prev.conn != conn && cli.instanceID != prev.instanceID {
				nextPID = sanitizeAutoProfileID(cli.instanceID)
				assignedProfileID = nextPID
			}
		}
		if nextPID != "" && nextPID != cli.profileID {
			b.failPendingForConnLocked(conn, "EXT_PROFILE_CHANGED", "profile changed during request")
			if b.byProfile[cli.profileID] == cli {
				delete(b.byProfile, cli.profileID)
			}
			if prev, exists := b.byProfile[nextPID]; exists && prev != nil && prev.conn != conn {
				if nextPID == "default" && cli.instanceID == "" {
					cutoff := now.Add(-20 * time.Second)
					kept := b.defaultEvictAt[:0]
					for _, ts := range b.defaultEvictAt {
						if ts.After(cutoff) {
							kept = append(kept, ts)
						}
					}
					b.defaultEvictAt = append(kept, now)
					if len(b.defaultEvictAt) >= 2 {
						b.defaultConflict = now
					}
				}
				replacedConn = prev.conn
				delete(b.clients, replacedConn)
				b.handlePendingOnReconnectLocked(replacedConn, conn, now)
			}
			cli.profileID = nextPID
			b.byProfile[nextPID] = cli
			if b.conn == replacedConn || b.conn == nil || nextPID == "default" {
				b.conn = conn
			}
		}
		profileID = cli.profileID
		b.mu.Unlock()
		if replacedConn != nil {
			_ = replacedConn.Close()
		}
		b.recordEventForProfile(profileID, "ext.hello", map[string]any{
			"extensionId":  msg.ExtensionID,
			"version":      msg.Version,
			"profileId":    profileID,
			"profileLabel": cli.profileLabel,
		})
		ack, _ := json.Marshal(WireMessage{
			Type:              "hello_ack",
			OK:                true,
			ProfileID:         profileID,
			AssignedProfileID: assignedProfileID,
			TS:                now.UnixMilli(),
		})
		_ = conn.WriteText(ack)
		b.replayPendingForConn(conn)

	case "ping":
		b.mu.Lock()
		cli, ok := b.clients[conn]
		if !ok || cli == nil {
			b.mu.Unlock()
			return
		}
		cli.lastSeenAt = now
		b.lastSeenAt = now
		b.mu.Unlock()
		pong, _ := json.Marshal(WireMessage{Type: "pong", TS: now.UnixMilli()})
		_ = conn.WriteText(pong)

	case "res":
		b.mu.Lock()
		cli, ok := b.clients[conn]
		if !ok || cli == nil {
			b.mu.Unlock()
			return
		}
		cli.lastSeenAt = now
		b.lastSeenAt = now
		entry, found := b.pending[msg.ID]
		if !found || entry == nil || entry.conn != conn || entry.needsReplay || !entry.matches(cli) {
			b.mu.Unlock()
			return
		}
		delete(b.pending, msg.ID)
		b.mu.Unlock()
		select {
		case entry.ch <- msg:
		default:
		}

	case "event":
		b.mu.Lock()
		cli, ok := b.clients[conn]
		if !ok || cli == nil {
			b.mu.Unlock()
			return
		}
		cli.lastSeenAt = now
		b.lastSeenAt = now
		profileID := cli.profileID
		b.mu.Unlock()
		b.recordRawEventForProfile(profileID, msg.Event, msg.Payload)
	}
}

func (b *Bridge) handlePendingOnReconnectLocked(oldConn, newConn *wsConn, now time.Time) {
	for id, entry := range b.pending {
		if entry == nil {
			delete(b.pending, id)
			continue
		}
		if oldConn != nil && entry.conn != oldConn {
			continue
		}
		if entry.replaySafe && !entry.replayed && len(entry.wire) > 0 && now.Sub(entry.createdAt) <= reconnectReplayWindow {
			entry.conn = newConn
			entry.needsReplay = true
			continue
		}
		delete(b.pending, id)
		select {
		case entry.ch <- WireMessage{
			Type:      "res",
			ID:        id,
			OK:        false,
			ErrorCode: "EXT_RECONNECTED",
			Error:     "extension reconnected (retryable)",
		}:
		default:
		}
	}
}

func (b *Bridge) replayPendingForConn(conn *wsConn) {
	type replayItem struct {
		id   string
		wire []byte
		ch   chan WireMessage
	}
	b.mu.Lock()
	cli, ok := b.clients[conn]
	if !ok {
		b.mu.Unlock()
		return
	}
	var toReplay []replayItem
	for id, entry := range b.pending {
		if entry != nil && entry.conn == conn && entry.needsReplay {
			if !entry.matches(cli) {
				delete(b.pending, id)
				entry.ch <- WireMessage{ID: id, Type: "res", ErrorCode: "EXT_PROFILE_CHANGED", Error: "worker binding changed on reconnect"}
				continue
			}
			entry.needsReplay = false
			entry.replayed = true
			toReplay = append(toReplay, replayItem{id: id, wire: entry.wire, ch: entry.ch})
		}
	}
	b.mu.Unlock()

	for _, item := range toReplay {
		if err := conn.WriteText(item.wire); err != nil {
			b.mu.Lock()
			if cur, ok := b.pending[item.id]; ok && cur.ch == item.ch {
				delete(b.pending, item.id)
			}
			b.mu.Unlock()
			select {
			case item.ch <- WireMessage{
				Type:      "res",
				ID:        item.id,
				OK:        false,
				ErrorCode: "EXT_RECONNECTED",
				Error:     "extension reconnect replay failed (retryable): " + err.Error(),
			}:
			default:
			}
		}
	}
}

func (b *Bridge) failPendingForConnLocked(conn *wsConn, code, message string) {
	for id, entry := range b.pending {
		if entry == nil {
			delete(b.pending, id)
			continue
		}
		if entry.conn != conn {
			continue
		}
		delete(b.pending, id)
		select {
		case entry.ch <- WireMessage{Type: "res", ID: id, OK: false, ErrorCode: code, Error: message}:
		default:
		}
	}
}

func (b *Bridge) failAllPendingLocked(code, message string) {
	for id, entry := range b.pending {
		delete(b.pending, id)
		if entry == nil {
			continue
		}
		select {
		case entry.ch <- WireMessage{Type: "res", ID: id, OK: false, ErrorCode: code, Error: message}:
		default:
		}
	}
}

func (b *Bridge) recordEvent(name string, payload any) {
	b.recordEventForProfile("", name, payload)
}

func (b *Bridge) recordEventForProfile(profileID, name string, payload any) {
	raw, _ := json.Marshal(payload)
	b.recordRawEventForProfile(profileID, name, raw)
}

func (b *Bridge) eventDispatchLoop() {
	for {
		select {
		case <-b.eventStop:
			return
		case <-b.eventNotify:
			for {
				b.mu.Lock()
				if b.closed || len(b.eventQueue) == 0 {
					b.mu.Unlock()
					break
				}
				item := b.eventQueue[0]
				b.eventQueue = b.eventQueue[1:]
				b.mu.Unlock()

				if item.cb != nil {
					item.cb(item.ev)
				}
				select {
				case <-b.eventStop:
					return
				default:
				}
			}
		}
	}
}

func (b *Bridge) recordRawEvent(name string, payload json.RawMessage) {
	b.recordRawEventForProfile("", name, payload)
}

func (b *Bridge) recordRawEventForProfile(profileID, name string, payload json.RawMessage) {
	b.mu.Lock()
	b.eventSeq++
	ev := EventRecord{
		Seq:       b.eventSeq,
		At:        time.Now().UTC(),
		ProfileID: strings.TrimSpace(profileID),
		Event:     name,
		Payload:   payload,
	}
	b.events = append(b.events, ev)
	const maxEvents = 64
	if len(b.events) > maxEvents {
		b.events = append([]EventRecord(nil), b.events[len(b.events)-maxEvents:]...)
	}
	if b.onEvent != nil && !b.closed {
		if len(b.eventQueue) >= maxQueuedEvents {
			b.eventQueue = b.eventQueue[1:]
		}
		b.eventQueue = append(b.eventQueue, queuedEvent{cb: b.onEvent, ev: ev})
		if b.eventNotify != nil {
			select {
			case b.eventNotify <- struct{}{}:
			default:
			}
		}
	}
	b.mu.Unlock()
}
