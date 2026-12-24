package errcode

import "errors"

// Code identifies a stable machine-readable CLI/domain error category.
type Code string

const (
	// ErrUnknownCommand indicates an unregistered top-level command name.
	ErrUnknownCommand Code = "ERR_UNKNOWN_COMMAND"
	// ErrInvalidUsage indicates invalid CLI flags, unknown help topics, or wrong arity.
	ErrInvalidUsage Code = "ERR_INVALID_USAGE"
	// ErrInternal indicates an unexpected runtime or I/O failure.
	ErrInternal Code = "ERR_INTERNAL"
)

// Error is a structured error carrying a stable machine Code.
type Error struct {
	Code    Code
	Message string
	Cause   error
}

// New creates a structured error without an underlying cause.
func New(code Code, message string) *Error {
	return &Error{
		Code:    code,
		Message: message,
	}
}

// Wrap creates a structured error wrapping an underlying cause.
func Wrap(code Code, message string, cause error) *Error {
	return &Error{
		Code:    code,
		Message: message,
		Cause:   cause,
	}
}

// Error formats the structured error as "[<Code>] <Message>" (with optional cause).
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	base := "[" + string(e.Code) + "]"
	if e.Message != "" {
		base += " " + e.Message
	}
	if e.Cause != nil {
		return base + ": " + e.Cause.Error()
	}
	return base
}

// Unwrap exposes the underlying cause for errors.Is / errors.As.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CodeOf extracts the first structured non-empty Code in err's unwrap chain.
// Plain text errors mentioning a code string return ("", false).
func CodeOf(err error) (Code, bool) {
	var target *Error
	if errors.As(err, &target) && target != nil && target.Code != "" {
		return target.Code, true
	}
	return "", false
}
