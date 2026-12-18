package extbridge

import (
	"context"
	"encoding/hex"
)

type jobIDKey struct{}
type turnKey struct{}

func WithJobID(ctx context.Context, jobID string) context.Context {
	return context.WithValue(ctx, jobIDKey{}, jobID)
}

func WithTurn(ctx context.Context, turn int) context.Context {
	return context.WithValue(ctx, turnKey{}, turn)
}

// Keep page text, URLs and filenames out of diagnostic bundles.
type RPCEvidence struct {
	BackgroundWindow *bool  `json:"backgroundWindow,omitempty"`
	Closed           bool   `json:"closed,omitempty"`
	EditMethod       string `json:"editMethod,omitempty"`
	UploadMethod     string `json:"uploadMethod,omitempty"`
	SubmitAction     string `json:"submitAction,omitempty"`
	EditFlags        int    `json:"editFlags,omitempty"`
	Quill            bool   `json:"quill,omitempty"`
	SettledMotion    int    `json:"settledAnimations,omitempty"`
	HadDraft         bool   `json:"hadDraft,omitempty"`
	FocusTransferred *bool  `json:"focusTransferred,omitempty"`
	ClickObserved    *bool  `json:"clickObserved,omitempty"`
	ClickCanceled    bool   `json:"clickCanceled,omitempty"`
	EnterCanceled    *bool  `json:"enterCanceled,omitempty"`
	EnterFailed      bool   `json:"enterFailed,omitempty"`
	EarlyHook        bool   `json:"earlyHook,omitempty"`
	StartupFrames    int    `json:"startupFrames,omitempty"`
	HookMs           int    `json:"hookMs,omitempty"`
	HookScripts      int    `json:"hookScripts,omitempty"`
	FailedScripts    int    `json:"failedScripts,omitempty"`
	RAFNative        int    `json:"rafNative,omitempty"`
	RAFFallback      int    `json:"rafFallback,omitempty"`
	EdgeFrame        bool   `json:"edgeFrame,omitempty"`
	ContentMs        int    `json:"contentMs,omitempty"`
	TimelineMs       int    `json:"timelineMs,omitempty"`
	GenerationSeen   *bool  `json:"generationRequest,omitempty"`
	BatchRequests    int    `json:"batchRequests,omitempty"`
	SendBlock        int    `json:"sendBlock,omitempty"`
	FirstLength      int    `json:"firstLength,omitempty"`
	NoticeDismissed  bool   `json:"noticeDismissed,omitempty"`
	Doubled          bool   `json:"doubled,omitempty"`
	NBSPOnly         bool   `json:"nbspOnly,omitempty"`
	MismatchOffset   int    `json:"mismatchOffset,omitempty"`
	UserCount        int    `json:"userCount,omitempty"`
	ResponseCount    int    `json:"responseCount,omitempty"`
	ResponseBound    bool   `json:"responseBound,omitempty"`
	Stage            string `json:"stage,omitempty"`
	WindowID         int    `json:"windowId,omitempty"`
	TabID            int    `json:"tabId,omitempty"`
	Generation       int64  `json:"generation,omitempty"`
	LockWaitMs       int64  `json:"lockWaitMs,omitempty"`
	PromptChars      int    `json:"promptChars,omitempty"`
	BoxLeft          int    `json:"boxLeft,omitempty"`
	Previews         int    `json:"previews,omitempty"`
	Polls            int    `json:"polls,omitempty"`
	BeforeQueries    int    `json:"beforeQueries,omitempty"`
	AfterQueries     int    `json:"afterQueries,omitempty"`
	ReplyChars       int    `json:"replyChars,omitempty"`
	ActiveFetches    int    `json:"activeFetches,omitempty"`
	Accepted         bool   `json:"accepted,omitempty"`
}

func (e *RPCEvidence) sanitize() {
	switch e.EditMethod {
	case "nativeValue", "execCommand", "paste", "domParagraphs":
	default:
		e.EditMethod = ""
	}
	switch e.UploadMethod {
	case "fileInput", "textbox_paste", "textbox_drop", "already_injected":
	default:
		e.UploadMethod = ""
	}
	if e.SubmitAction != "enter" && e.SubmitAction != "click" {
		e.SubmitAction = ""
	}
	switch e.Stage {
	case "OPEN", "PREPARE", "UPLOAD", "INJECT", "SUBMIT", "ACK", "GENERATE", "EXTRACT", "CLEANUP", "QUEUE":
	default:
		e.Stage = ""
	}
}

func validatedBuildID(s string) string {
	if len(s) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return s
}

func (p *pendingCall) matches(c *extClient) bool {
	return c != nil && (p.profileID == "" || p.profileID == c.profileID) &&
		(p.instanceID == "" || p.instanceID == c.instanceID) && (p.buildID == "" || p.buildID == c.buildID)
}

// Losing the receipt after dispatch does not prove that the page rejected the action.
func deliveryError(method, code, message string) *RPCError {
	switch code {
	case "EXT_RECONNECTED", "EXT_DISCONNECTED", "EXT_WRITE_FAILED", "EXT_TIMEOUT", "EXT_PROFILE_CHANGED", "BRIDGE_CLOSED", "EXT_DISPLACED", "EXT_ORIGIN_RESET":
		switch method {
		case "worker.send":
			return &RPCError{Code: "SUBMIT_UNKNOWN", Message: code + ": no confirmed receipt"}
		case "worker.uploadFile":
			return &RPCError{Code: "UPLOAD_UNKNOWN", Message: code + ": no confirmed receipt"}
		}
	}
	return &RPCError{Code: code, Message: message, Retryable: isRetryableErrorCode(code)}
}
