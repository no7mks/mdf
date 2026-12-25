package errcode_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
)

func TestErrorFormattingAndUnwrap(t *testing.T) {
	cause := errors.New("broken pipe")

	tests := []struct {
		name     string
		err      *errcode.Error
		wantMsg  string
		wantWrap error
	}{
		{
			name:     "nil receiver",
			err:      nil,
			wantMsg:  "",
			wantWrap: nil,
		},
		{
			name:     "code with message",
			err:      errcode.New(errcode.ErrUnknownCommand, `unknown command "foo"`),
			wantMsg:  `[ERR_UNKNOWN_COMMAND] unknown command "foo"`,
			wantWrap: nil,
		},
		{
			name:     "code with empty message",
			err:      errcode.New(errcode.ErrInvalidUsage, ""),
			wantMsg:  "[ERR_INVALID_USAGE]",
			wantWrap: nil,
		},
		{
			name:     "code with message and cause",
			err:      errcode.Wrap(errcode.ErrInternal, "write stdout", cause),
			wantMsg:  "[ERR_INTERNAL] write stdout: broken pipe",
			wantWrap: cause,
		},
		{
			name:     "code with empty message and cause",
			err:      errcode.Wrap(errcode.ErrInternal, "", cause),
			wantMsg:  "[ERR_INTERNAL]: broken pipe",
			wantWrap: cause,
		},
		{
			name:     "check failed code",
			err:      errcode.New(errcode.ErrCheckFailed, "2 check finding(s)"),
			wantMsg:  "[ERR_CHECK_FAILED] 2 check finding(s)",
			wantWrap: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.wantMsg {
				t.Errorf("Error() = %q, want %q", got, tc.wantMsg)
			}
			if got := tc.err.Unwrap(); got != tc.wantWrap {
				t.Errorf("Unwrap() = %v, want %v", got, tc.wantWrap)
			}
			if tc.wantWrap != nil && !errors.Is(tc.err, tc.wantWrap) {
				t.Errorf("errors.Is(%v, %v) = false, want true", tc.err, tc.wantWrap)
			}
		})
	}
}

func TestCodeOf(t *testing.T) {
	var typedNil *errcode.Error
	wrapped := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", errcode.New(errcode.ErrInvalidUsage, "bad flag")))

	tests := []struct {
		name     string
		err      error
		wantCode errcode.Code
		wantOK   bool
	}{
		{
			name:     "nil error",
			err:      nil,
			wantCode: "",
			wantOK:   false,
		},
		{
			name:     "typed nil *Error",
			err:      typedNil,
			wantCode: "",
			wantOK:   false,
		},
		{
			name:     "empty code struct",
			err:      &errcode.Error{Message: "missing code"},
			wantCode: "",
			wantOK:   false,
		},
		{
			name:     "plain text masquerading as errcode",
			err:      errors.New("[ERR_UNKNOWN_COMMAND] fake error text"),
			wantCode: "",
			wantOK:   false,
		},
		{
			name:     "direct structured error",
			err:      errcode.New(errcode.ErrUnknownCommand, "bad cmd"),
			wantCode: errcode.ErrUnknownCommand,
			wantOK:   true,
		},
		{
			name:     "multi-layer fmt.Errorf wrapped error",
			err:      wrapped,
			wantCode: errcode.ErrInvalidUsage,
			wantOK:   true,
		},
		{
			name:     "forge unavailable error",
			err:      errcode.New(errcode.ErrForgeUnavailable, "gh missing"),
			wantCode: errcode.ErrForgeUnavailable,
			wantOK:   true,
		},
		{
			name:     "forge auth error",
			err:      errcode.New(errcode.ErrForgeAuth, "401 unauthorized"),
			wantCode: errcode.ErrForgeAuth,
			wantOK:   true,
		},
		{
			name:     "forge not found error",
			err:      errcode.New(errcode.ErrForgeNotFound, "pr 404"),
			wantCode: errcode.ErrForgeNotFound,
			wantOK:   true,
		},
		{
			name:     "forge response error",
			err:      errcode.New(errcode.ErrForgeResponse, "truncated pagination"),
			wantCode: errcode.ErrForgeResponse,
			wantOK:   true,
		},
		{
			name:     "fact failed error",
			err:      errcode.New(errcode.ErrFactFailed, "unrevised deleted surface"),
			wantCode: errcode.ErrFactFailed,
			wantOK:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := errcode.CodeOf(tc.err)
			if ok != tc.wantOK || got != tc.wantCode {
				t.Errorf("CodeOf(%v) = (%q, %v), want (%q, %v)", tc.err, got, ok, tc.wantCode, tc.wantOK)
			}
		})
	}
}
