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
	// ErrConfigInvalid indicates invalid YAML syntax, cross-scope config keys, path escapes, or dependency cycles.
	ErrConfigInvalid Code = "ERR_CONFIG_INVALID"
	// ErrPinMismatch indicates missing or mismatched symmetric pin anchors between config and thin entry scripts.
	ErrPinMismatch Code = "ERR_PIN_MISMATCH"
	// ErrNotGitRepo indicates the target directory is not inside a valid Git repository or worktree.
	ErrNotGitRepo Code = "ERR_NOT_GIT_REPO"
	// ErrShallowHistory indicates a shallow clone lacks history to compute merge-base against the target ref.
	ErrShallowHistory Code = "ERR_SHALLOW_HISTORY"
	// ErrMergeConflict indicates unresolved merge conflicts in the working tree or index.
	ErrMergeConflict Code = "ERR_MERGE_CONFLICT"

	// Step 2A (check)
	// ErrCheckFailed indicates one or more deterministic repository check invariants failed.
	ErrCheckFailed Code = "ERR_CHECK_FAILED"

	// Step 2B (worktree)
	// ErrTargetNotFound indicates a missing target branch, baseline ref, or unborn HEAD.
	ErrTargetNotFound Code = "ERR_TARGET_NOT_FOUND"
	// ErrWorktreeConflict indicates an existing branch, occupied/prunable worktree path, slug collision, or ambiguous target.
	ErrWorktreeConflict Code = "ERR_WORKTREE_CONFLICT"
	// ErrWorktreeProtected indicates an operation attempted against a protected branch, deploy/main/locked/caller worktree, or mismatched identity.
	ErrWorktreeProtected Code = "ERR_WORKTREE_PROTECTED"
	// ErrWorktreeUnclean indicates an ongoing Git operation, dirty tracked/untracked/submodule state, or non-disposable/secret ignored files.
	ErrWorktreeUnclean Code = "ERR_WORKTREE_UNCLEAN"
	// ErrSquashUnsafe indicates an explicit --base ref violates the safe first-parent unshared tail boundary.
	ErrSquashUnsafe Code = "ERR_SQUASH_UNSAFE"

	// Step 2D (forge / pr)
	// ErrForgeUnavailable indicates missing forge CLI/remote or unreachable/rate-limited forge endpoint.
	ErrForgeUnavailable Code = "ERR_FORGE_UNAVAILABLE"
	// ErrForgeAuth indicates unauthenticated forge CLI or insufficient endpoint permissions.
	ErrForgeAuth Code = "ERR_FORGE_AUTH"
	// ErrForgeNotFound indicates the requested pull request, branch PR, or workflow run was not found.
	ErrForgeNotFound Code = "ERR_FORGE_NOT_FOUND"
	// ErrForgeResponse indicates malformed, truncated, inconsistent, or stale forge API responses.
	ErrForgeResponse Code = "ERR_FORGE_RESPONSE"

	// Step 3B (fact)
	// ErrFactFailed indicates deterministic fact-audit quick check failure, dirty submodule blocking clean record,
	// or unstored worktree blob concurrent mismatch requiring recomputation.
	ErrFactFailed Code = "ERR_FACT_FAILED"

	// Step 4A (route / delivery / pr / merge / close-out)
	// ErrDeliveryBlocked indicates candidate H has unclosed quality gates (verify/cr/fa),
	// uncommitted diverged W!=H paths, empty delivery commits (B == H), PR identity/Draft mismatch,
	// non-fast-forward remote divergence, or remote branch lease conflict.
	ErrDeliveryBlocked Code = "ERR_DELIVERY_BLOCKED"
	// ErrNotMerged indicates the delivery branch head is not confirmed merged into the target branch
	// (including closed-without-merge PRs or local unpushed commits ahead of a merged PR head).
	ErrNotMerged Code = "ERR_NOT_MERGED"
	// ErrNoProgress indicates 3 consecutive attempts with the same input digest and same root-cause
	// failure signature without narrowing the failure scope (#36, #73).
	ErrNoProgress Code = "ERR_NO_PROGRESS"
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
