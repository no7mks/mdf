package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
)

// ExecResult holds the captured outputs of a single subprocess execution.
type ExecResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// ExecRunner executes external forge CLI commands without shell interpolation.
type ExecRunner interface {
	Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (ExecResult, error)
}

// OSExecRunner executes commands via standard PATH lookup with deterministic non-interactive env.
type OSExecRunner struct{}

// Run executes name with args directly via os/exec (no shell) and fixed deterministic env.
func (OSExecRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (ExecResult, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return ExecResult{}, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("%s executable not found in PATH", name), err)
	}
	if ctx.Err() != nil {
		return ExecResult{}, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("%s command canceled", name), ctx.Err())
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = buildFixedEnv(os.Environ(), env)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if runErr == nil {
		return ExecResult{ExitCode: 0, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
	}
	if ctx.Err() != nil {
		return ExecResult{}, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("%s command canceled", name), ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return ExecResult{ExitCode: exitErr.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
	}
	return ExecResult{}, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("exec %s", name), runErr)
}

func buildFixedEnv(base, extra []string) []string {
	fixed := []string{"GH_PROMPT_DISABLED=1", "NO_COLOR=1", "LC_ALL=C"}
	overrides := make([]string, 0, len(extra)+len(fixed))
	overrides = append(overrides, extra...)
	overrides = append(overrides, fixed...)

	drop := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			drop[kv[:eq]] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			if _, ok := drop[kv[:eq]]; ok {
				continue
			}
		}
		out = append(out, kv)
	}
	// Apply extra first, then fixed overrides last so fixed keys always win.
	extraFiltered := make([]string, 0, len(extra))
	fixedKeys := map[string]struct{}{"GH_PROMPT_DISABLED": {}, "NO_COLOR": {}, "LC_ALL": {}}
	for _, kv := range extra {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			if _, isFixed := fixedKeys[kv[:eq]]; isFixed {
				continue
			}
		}
		extraFiltered = append(extraFiltered, kv)
	}
	out = append(out, extraFiltered...)
	out = append(out, fixed...)
	return out
}

type transientError struct {
	err error
}

func (e transientError) Error() string { return e.err.Error() }
func (e transientError) Unwrap() error { return e.err }

// MarkTransient marks err as a retryable transient forge failure while preserving errcode unwrapping.
func MarkTransient(err error) error {
	if err == nil {
		return nil
	}
	return transientError{err: err}
}

// IsTransient reports whether err represents a retryable transient forge error.
func IsTransient(err error) bool {
	var target transientError
	return errors.As(err, &target)
}

// RepoRef identifies a validated GitHub repository slug.
type RepoRef struct {
	Host  string `json:"host"`
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

// Slug returns "<owner>/<name>".
func (r RepoRef) Slug() string {
	return r.Owner + "/" + r.Name
}

// ValidateRepoSlug strictly validates "<owner>/<repo>" against path traversal and flag injection.
func ValidateRepoSlug(slug string) (RepoRef, error) {
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || !isValidRepoSegment(parts[0]) || !isValidRepoSegment(parts[1]) {
		return RepoRef{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid repository slug %q (expected <owner>/<repo>)", slug))
	}
	return RepoRef{
		Host:  "github.com",
		Owner: parts[0],
		Name:  parts[1],
	}, nil
}

func isValidRepoSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || seg[0] == '-' {
		return false
	}
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

// ParseGitHubRemote extracts a validated github.com RepoRef from HTTPS, SCP-like, or ssh:// remote URLs.
func ParseGitHubRemote(rawURL string) (RepoRef, bool) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return RepoRef{}, false
	}
	var host, pathPart string
	if !strings.Contains(raw, "://") {
		// SCP-like syntax: git@github.com:owner/repo(.git)
		at := strings.IndexByte(raw, '@')
		colon := strings.IndexByte(raw, ':')
		if at < 0 || colon <= at+1 {
			return RepoRef{}, false
		}
		host = raw[at+1 : colon]
		pathPart = raw[colon+1:]
	} else {
		u, err := url.Parse(raw)
		if err != nil {
			return RepoRef{}, false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && scheme != "http" && scheme != "ssh" {
			return RepoRef{}, false
		}
		host = u.Hostname()
		pathPart = strings.TrimPrefix(u.Path, "/")
	}

	if !strings.EqualFold(host, "github.com") {
		return RepoRef{}, false
	}
	pathPart = strings.TrimSuffix(pathPart, "/")
	pathPart = strings.TrimSuffix(pathPart, ".git")
	ref, err := ValidateRepoSlug(pathPart)
	if err != nil {
		return RepoRef{}, false
	}
	return ref, true
}

// IsValidSHA40 reports whether s is a 40-character lowercase hexadecimal Git object ID.
func IsValidSHA40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

// PullRequest is the normalized domain model of a pull request.
type PullRequest struct {
	Number         int       `json:"number"`
	State          string    `json:"state"`
	Draft          bool      `json:"draft,omitempty"`
	Merged         bool      `json:"merged"`
	SameRepo       bool      `json:"same_repo"`
	Title          string    `json:"title,omitempty"`
	Body           string    `json:"body,omitempty"`
	HeadSHA        string    `json:"head_sha"`
	HeadRef        string    `json:"head_ref"`
	BaseRef        string    `json:"base_ref"`
	MergeCommitSHA string    `json:"merge_commit_sha,omitempty"`
	Mergeability   string    `json:"mergeability"`
	CreatedAt      time.Time `json:"created_at"`
	URL            string    `json:"url,omitempty"`
}

// CreatePRInput carries the payload to open a new pull request.
type CreatePRInput struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Draft bool   `json:"draft,omitempty"`
}

// UpdatePRInput carries optional fields to update an existing pull request.
type UpdatePRInput struct {
	Title *string `json:"title,omitempty"`
	Body  *string `json:"body,omitempty"`
	Base  string  `json:"base,omitempty"`
}

// MergePROptions configures a remote pull request merge pinned to HeadSHA.
type MergePROptions struct {
	HeadSHA     string `json:"sha"`
	Method      string `json:"merge_method,omitempty"`
	CommitTitle string `json:"commit_title,omitempty"`
}

// MergePRResult captures the response of a remote pull request merge.
type MergePRResult struct {
	SHA     string `json:"sha"`
	Merged  bool   `json:"merged"`
	Message string `json:"message,omitempty"`
}

// CheckItem represents a single correlated workflow run, job, check run, or commit status.
type CheckItem struct {
	Kind             string `json:"kind"`
	ID               int64  `json:"id,omitempty"`
	RunID            int64  `json:"run_id,omitempty"`
	Attempt          int    `json:"attempt,omitempty"`
	Name             string `json:"name"`
	Event            string `json:"event,omitempty"`
	Status           string `json:"status"`
	Conclusion       string `json:"conclusion"`
	HeadSHA          string `json:"head_sha,omitempty"`
	CorrelatedToHead bool   `json:"correlated_to_head"`
	ExpectedSkip     bool   `json:"expected_skip,omitempty"`
	URL              string `json:"url,omitempty"`
}

// Review represents the latest effective decision state of a single reviewer.
type Review struct {
	ID          int64     `json:"id"`
	Author      string    `json:"author"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// Comment represents a PR issue comment, inline review comment, or non-empty review body.
type Comment struct {
	Kind      string    `json:"kind"`
	ID        int64     `json:"id"`
	Author    string    `json:"author,omitempty"`
	Body      string    `json:"body"`
	UpdatedAt time.Time `json:"updated_at"`
	Version   string    `json:"version"`
	URL       string    `json:"url,omitempty"`
}

// SnapshotOptions passes explicit and previously tracked run IDs into FetchSnapshot.
type SnapshotOptions struct {
	OriginRunIDs []int64
	KnownRunIDs  []int64
}

// PRSnapshot is a complete single-poll observation of a pull request.
type PRSnapshot struct {
	Pull                 PullRequest `json:"pull"`
	Checks               []CheckItem `json:"checks"`
	AwaitingIGDownstream bool        `json:"awaiting_ig_downstream,omitempty"`
	Reviews              []Review    `json:"reviews,omitempty"`
	Comments             []Comment   `json:"comments,omitempty"`
}

// PRClient defines the pull request query and delivery mutation interface.
type PRClient interface {
	ResolvePR(ctx context.Context, branch string, number int) (PullRequest, error)
	FetchSnapshot(ctx context.Context, prNumber int, opts SnapshotOptions) (PRSnapshot, error)
	CreatePR(ctx context.Context, in CreatePRInput) (PullRequest, error)
	UpdatePR(ctx context.Context, prNumber int, in UpdatePRInput) (PullRequest, error)
	MergePR(ctx context.Context, prNumber int, opts MergePROptions) (MergePRResult, error)
}
