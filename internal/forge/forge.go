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

func parseRemoteHostPath(rawURL string) (host, pathPart string, ok bool) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" || strings.ContainsAny(raw, "?#") {
		return "", "", false
	}
	if !strings.Contains(raw, "://") {
		at := strings.IndexByte(raw, '@')
		colon := strings.IndexByte(raw, ':')
		if at < 0 || colon <= at+1 || strings.ContainsRune(raw[:at], '/') {
			return "", "", false
		}
		return raw[at+1 : colon], raw[colon+1:], true
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	if s := strings.ToLower(u.Scheme); s != "https" && s != "http" && s != "ssh" {
		return "", "", false
	}
	return u.Hostname(), strings.TrimPrefix(u.Path, "/"), true
}

// ParseGitHubRemote extracts a validated github.com RepoRef from HTTPS, SCP-like, or ssh:// remote URLs.
func ParseGitHubRemote(rawURL string) (RepoRef, bool) {
	host, pathPart, ok := parseRemoteHostPath(rawURL)
	if !ok || !strings.EqualFold(host, "github.com") {
		return RepoRef{}, false
	}
	pathPart = strings.TrimSuffix(strings.TrimSuffix(pathPart, "/"), ".git")
	ref, err := ValidateRepoSlug(pathPart)
	if err != nil {
		return RepoRef{}, false
	}
	return ref, true
}

func isValidDomainHost(host string) bool {
	if host == "" || !strings.ContainsRune(host, '.') {
		return false
	}
	for _, lbl := range strings.Split(host, ".") {
		if len(lbl) == 0 || len(lbl) > 63 || lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return false
		}
		for i := 0; i < len(lbl); i++ {
			b := lbl[i]
			if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
				return false
			}
		}
	}
	return true
}

// NormalizeGitLabHost validates and normalizes a non-github.com domain hostname (e.g. from GITLAB_HOST).
func NormalizeGitLabHost(raw string) (string, bool) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if h == "" || h == "github.com" || !isValidDomainHost(h) {
		return "", false
	}
	return h, true
}

// IsGitLabHost reports whether host identifies gitlab.com, a gitlab.* / *.gitlab.* host,
// or matches the validated non-github.com extraHost (e.g. GITLAB_HOST).
func IsGitLabHost(host, extraHost string) bool {
	h, ok := NormalizeGitLabHost(host)
	if !ok {
		return false
	}
	if h == "gitlab.com" || strings.HasPrefix(h, "gitlab.") || strings.Contains(h, ".gitlab.") {
		return true
	}
	eh, ok := NormalizeGitLabHost(extraHost)
	return ok && h == eh
}

// ParseGitLabRemote extracts a validated GitLab RepoRef (supporting 2+ segment subgroups
// and self-hosted hosts matching gitlab.*/*.gitlab.* or extraHost) from HTTPS, HTTP, SCP-like, or ssh:// URLs.
func ParseGitLabRemote(rawURL, extraHost string) (RepoRef, bool) {
	host, pathPart, ok := parseRemoteHostPath(rawURL)
	if !ok || !IsGitLabHost(host, extraHost) {
		return RepoRef{}, false
	}
	normHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	pathPart = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(pathPart, "/"), ".git"), "/")
	parts := strings.Split(pathPart, "/")
	if len(parts) < 2 {
		return RepoRef{}, false
	}
	for _, seg := range parts {
		if !isValidRepoSegment(seg) {
			return RepoRef{}, false
		}
	}
	return RepoRef{Host: normHost, Owner: strings.Join(parts[:len(parts)-1], "/"), Name: parts[len(parts)-1]}, true
}

// ParseRepoArg parses a CLI --repo argument.
// When an explicit domain host is provided (3+ segments and valid domain first segment),
// github.com requires exactly 2 remaining segments while non-github.com hosts allow 2+ subgroup segments.
// Hostless relative paths (2+ segments) leave Host empty for runtime provider resolution.
func ParseRepoArg(raw string) (RepoRef, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "?#") {
		return RepoRef{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid repository argument %q", raw))
	}
	parts := strings.Split(raw, "/")
	if len(parts) < 2 {
		return RepoRef{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid repository argument %q (expected <owner>/<repo> or <host>/<namespace>/<repo>)", raw))
	}
	host := ""
	repoParts := parts
	if len(parts) >= 3 && strings.ContainsRune(parts[0], '.') {
		normHost := strings.ToLower(strings.TrimSuffix(parts[0], "."))
		if isValidDomainHost(normHost) {
			host = normHost
			repoParts = parts[1:]
			if host == "github.com" && len(repoParts) != 2 {
				return RepoRef{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitHub repository %q (expected github.com/<owner>/<repo>)", raw))
			}
		}
	}
	if len(repoParts) < 2 {
		return RepoRef{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid repository argument %q", raw))
	}
	for _, seg := range repoParts {
		if !isValidRepoSegment(seg) {
			return RepoRef{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid repository segment %q in %q", seg, raw))
		}
	}
	return RepoRef{
		Host:  host,
		Owner: strings.Join(repoParts[:len(repoParts)-1], "/"),
		Name:  repoParts[len(repoParts)-1],
	}, nil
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
