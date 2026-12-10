package output

import (
	"fmt"
	"io"
)

// Exit codes (DESIGN.md §6).
const (
	ExitOK         = 0
	ExitInternal   = 1
	ExitUsage      = 2
	ExitNotFound   = 3
	ExitPermission = 4
	ExitBridge     = 5
	ExitPartial    = 6
	ExitProfile    = 7
)

// Stable error codes.
const (
	CodeInternal         = "INTERNAL"
	CodeUsage            = "USAGE"
	CodeNotFound         = "NOT_FOUND"
	CodePermissionDenied = "PERMISSION_DENIED"
	CodeAdminTTYRequired = "ADMIN_TTY_REQUIRED"
	CodeBridgeUnreach    = "BRIDGE_UNREACHABLE"
	CodeBridgeAuth       = "BRIDGE_AUTH"
	CodeBridgeTLS        = "BRIDGE_TLS"
	CodeBridgeNotPinned  = "BRIDGE_NOT_PINNED"
	CodeBridgeProtocol   = "BRIDGE_PROTOCOL"
	CodeProfileAuth      = "PROFILE_AUTH"
	CodeAdminAuth        = "ADMIN_AUTH"
	CodeConfigSeal       = "CONFIG_SEAL_INVALID"
	CodeConfigInvalid    = "CONFIG_INVALID"
	CodeNotInitialized   = "NOT_INITIALIZED"
	CodeAlreadyInit      = "ALREADY_INITIALIZED"
	CodeDoctorFailed     = "DOCTOR_FAILED"
	CodeRefStale         = "REF_STALE"
	CodeRefAmbiguous     = "REF_AMBIGUOUS"
	CodeRateLimited      = "RATE_LIMITED"
)

// Error is a structured failure with a stable code and exit status.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Needed  string `json:"needed,omitempty"`
	Hint    string `json:"hint,omitempty"`
	Exit    int    `json:"-"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Errorf builds an Error.
func Errorf(exit int, code, format string, args ...any) *Error {
	return &Error{Code: code, Exit: exit, Message: fmt.Sprintf(format, args...)}
}

// WithHint returns e with a hint attached.
func (e *Error) WithHint(format string, args ...any) *Error {
	e.Hint = fmt.Sprintf(format, args...)
	return e
}

type envelope struct {
	Error *Error `json:"error"`
}

func (e envelope) RenderText(w io.Writer) {
	fmt.Fprintf(w, "error: %s\n  %s\n", e.Error.Code, e.Error.Message)
	if e.Error.Needed != "" {
		fmt.Fprintf(w, "  needed: %s\n", e.Error.Needed)
	}
	if e.Error.Hint != "" {
		fmt.Fprintf(w, "  hint: %s\n", e.Error.Hint)
	}
}

// WriteError writes the error envelope to w (stdout, per DESIGN.md §6).
func WriteError(w io.Writer, f Format, e *Error) error {
	return Write(w, f, envelope{Error: e})
}
