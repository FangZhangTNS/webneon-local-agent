package protocol

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// AccountAction hints consumed by AccountPool outcome reporters when a turn fails.
const (
	AccountActionNone               = ""
	AccountActionMarkNotNeon        = "mark_not_neon"
	AccountActionMarkNeedsLogin     = "mark_needs_login"
	AccountActionMarkQuotaExhausted = "mark_quota_exhausted"
	AccountActionCooldown           = "cooldown"
	AccountActionShortCooldown      = "short_cooldown"
)

// DomainError is a structured, typed domain error that carries machine-readable
// error code, HTTP status, retryability, optional account-pool action hint,
// human message, and wrapped underlying cause.
type DomainError struct {
	Code          string `json:"code"`
	HTTPStatus    int    `json:"httpStatus"`
	Retryable     bool   `json:"retryable,omitempty"`
	AccountAction string `json:"accountAction,omitempty"`
	Message       string `json:"message"`
	Cause         error  `json:"-"`
}

func (e *DomainError) Error() string {
	if e == nil {
		return ""
	}
	code := strings.TrimSpace(e.Code)
	msg := strings.TrimSpace(e.Message)
	if msg == "" && e.Cause != nil {
		msg = strings.TrimSpace(e.Cause.Error())
	}
	if code == "" {
		return msg
	}
	if msg == "" {
		return code
	}
	if strings.HasPrefix(msg, code+":") {
		return msg
	}
	return code + ": " + msg
}

func (e *DomainError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func AsDomainError(err error) (*DomainError, bool) {
	if err == nil {
		return nil, false
	}
	var de *DomainError
	if errors.As(err, &de) && de != nil {
		return de, true
	}
	return nil, false
}

func NewDomainError(code string, httpStatus int, retryable bool, accountAction, message string, cause error) *DomainError {
	if httpStatus <= 0 {
		httpStatus = http.StatusBadRequest
	}
	return &DomainError{
		Code:          strings.TrimSpace(code),
		HTTPStatus:    httpStatus,
		Retryable:     retryable,
		AccountAction: strings.TrimSpace(accountAction),
		Message:       strings.TrimSpace(message),
		Cause:         cause,
	}
}

func ErrExtNotConnected(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "WebNeon Chrome extension is not connected (load extension/ in Chrome; default port 17325)"
	}
	return NewDomainError("EXT_NOT_CONNECTED", http.StatusServiceUnavailable, true, AccountActionNone, msg, nil)
}

func ErrExtProfileNotConnected(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "target Chrome profile is offline; run `wla accounts wake` or open the profile in Chrome"
	}
	return NewDomainError("EXT_PROFILE_NOT_CONNECTED", http.StatusServiceUnavailable, true, AccountActionNone, msg, nil)
}

func ErrNotNeon(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "Gemini page is not in Neon task mode"
	}
	return NewDomainError("NOT_NEON_TASK_MODE", http.StatusConflict, true, AccountActionMarkNotNeon, msg, nil)
}

func ErrNoPaidAccount(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "no paid WebLLM account available in account pool"
	}
	return NewDomainError("NO_PAID_ACCOUNT", http.StatusConflict, false, AccountActionNone, msg, nil)
}

func ErrTurnInProgress(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "This session is already running a turn. Wait for completion or click Stop first."
	}
	return NewDomainError("TURN_IN_PROGRESS", http.StatusConflict, true, AccountActionNone, msg, nil)
}

func ErrBackendDisabled(backend, detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = fmt.Sprintf("backend %q is disabled", strings.TrimSpace(backend))
	}
	return NewDomainError("BACKEND_DISABLED", http.StatusBadRequest, false, AccountActionNone, msg, nil)
}

func ErrGeminiCaptcha(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "Google verification (/sorry) encountered; manual intervention required"
	}
	return NewDomainError("GEMINI_CAPTCHA", http.StatusConflict, true, AccountActionCooldown, msg, nil)
}

func ErrGeminiNeedsLogin(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "Gemini account is signed out; login required"
	}
	return NewDomainError("GEMINI_LOGIN_REQUIRED", http.StatusUnauthorized, false, AccountActionMarkNeedsLogin, msg, nil)
}

func ErrQuotaExhausted(detail string) *DomainError {
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "account quota exhausted"
	}
	return NewDomainError("QUOTA_EXHAUSTED", http.StatusConflict, true, AccountActionMarkQuotaExhausted, msg, nil)
}
