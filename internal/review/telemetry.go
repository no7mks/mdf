package review

import (
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/scope"
)

// SecretSuspect records a redacted credential-pattern location on an added diff line.
// Plaintext secrets are NEVER emitted.
type SecretSuspect struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Kind string `json:"kind"`
}

// Telemetry holds non-blocking objective structural signals over the review diff.
type Telemetry struct {
	AddedLines             int             `json:"added_lines"`
	DeletedLines           int             `json:"deleted_lines"`
	TextFiles              int             `json:"text_files"`
	BinaryFiles            int             `json:"binary_files"`
	DeletedAssertions      int             `json:"deleted_assertions"`
	SecretSuspects         []SecretSuspect `json:"secret_suspects,omitempty"`
	MatchedTrustBoundaries []string        `json:"matched_trust_boundaries,omitempty"`
}

func computeTelemetry(files []ChangedFile, trustBoundaries []string) Telemetry {
	var t Telemetry
	tbSet := make(map[string]struct{})

	for _, f := range files {
		t.AddedLines += f.AddedLines
		t.DeletedLines += f.DeletedLines
		if f.IsBinary {
			t.BinaryFiles++
		} else {
			t.TextFiles++
		}
		for _, tb := range trustBoundaries {
			if scope.PathMatchesPrefix(f.Path, tb) {
				tbSet[tb] = struct{}{}
			}
		}
		if f.IsBinary || f.Diff == "" {
			continue
		}
		isTest := isTestFile(f.Path)
		newLineNo := 0
		for _, line := range strings.Split(f.Diff, "\n") {
			if strings.HasPrefix(line, "@@ ") {
				newLineNo = parseHunkNewStart(line)
				continue
			}
			if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "\\ ") {
				continue
			}
			if strings.HasPrefix(line, "+") {
				body := line[1:]
				if kind := detectSecretKind(body); kind != "" {
					t.SecretSuspects = append(t.SecretSuspects, SecretSuspect{
						Path: f.Path,
						Line: newLineNo,
						Kind: kind,
					})
				}
				newLineNo++
			} else if strings.HasPrefix(line, "-") {
				if isTest && looksLikeAssertion(line[1:]) {
					t.DeletedAssertions++
				}
			} else if strings.HasPrefix(line, " ") {
				newLineNo++
			}
		}
	}

	if len(tbSet) > 0 {
		t.MatchedTrustBoundaries = sortedMapKeys(tbSet)
	}
	sort.Slice(t.SecretSuspects, func(i, j int) bool {
		if t.SecretSuspects[i].Path != t.SecretSuspects[j].Path {
			return t.SecretSuspects[i].Path < t.SecretSuspects[j].Path
		}
		if t.SecretSuspects[i].Line != t.SecretSuspects[j].Line {
			return t.SecretSuspects[i].Line < t.SecretSuspects[j].Line
		}
		return t.SecretSuspects[i].Kind < t.SecretSuspects[j].Kind
	})
	return t
}

func isTestFile(p string) bool {
	lower := strings.ToLower(p)
	return strings.HasSuffix(lower, "_test.go") ||
		strings.Contains(lower, ".test.") ||
		strings.Contains(lower, ".spec.") ||
		strings.HasPrefix(baseName(lower), "test_")
}

func baseName(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func looksLikeAssertion(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "#") {
		return false
	}
	for _, tok := range []string{"t.Error", "t.Fatal", "Assert", "assert", "require.", "expect("} {
		if strings.Contains(s, tok) {
			return true
		}
	}
	return false
}

func parseHunkNewStart(header string) int {
	plusIdx := strings.IndexByte(header, '+')
	if plusIdx < 0 {
		return 0
	}
	rest := header[plusIdx+1:]
	n := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func detectSecretKind(line string) string {
	if strings.Contains(line, "BEGIN ") && strings.Contains(line, "PRIVATE KEY") {
		return "private_key_block"
	}
	if hasAWSAccessKey(line) {
		return "aws_access_key"
	}
	for _, pref := range []string{"ghp_", "gho_", "ghu_", "ghs_", "github_pat_"} {
		if idx := strings.Index(line, pref); idx >= 0 && countTokenRun(line[idx+len(pref):]) >= 16 {
			return "github_token"
		}
	}
	if hasGenericSecretAssignment(line) {
		return "generic_secret_assignment"
	}
	return ""
}

func hasAWSAccessKey(s string) bool {
	for i := 0; i+20 <= len(s); i++ {
		if s[i:i+4] != "AKIA" {
			continue
		}
		ok := true
		for j := 4; j < 20; j++ {
			c := s[i+j]
			if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func countTokenRun(s string) int {
	n := 0
	for n < len(s) {
		c := s[n]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			n++
			continue
		}
		break
	}
	return n
}

func hasGenericSecretAssignment(line string) bool {
	lower := strings.ToLower(line)
	matchedKey := false
	for _, kw := range []string{"api_key", "apikey", "secret_key", "access_token", "auth_token", "client_secret", "password"} {
		if strings.Contains(lower, kw) {
			matchedKey = true
			break
		}
	}
	if !matchedKey {
		return false
	}
	sep := strings.IndexAny(line, "=:")
	if sep < 0 {
		return false
	}
	rhs := strings.TrimSpace(line[sep+1:])
	if len(rhs) < 2 {
		return false
	}
	quote := rhs[0]
	if quote != '"' && quote != '\'' && quote != '`' {
		return false
	}
	end := strings.IndexByte(rhs[1:], quote)
	if end < 10 {
		return false
	}
	val := strings.ToLower(rhs[1 : 1+end])
	for _, benign := range []string{"example", "dummy", "placeholder", "changeme", "xxxx", "<"} {
		if strings.Contains(val, benign) {
			return false
		}
	}
	return true
}
