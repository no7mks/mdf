package dispatch_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/dispatch"
)

type failingWriter struct {
	err error
}

func (f failingWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestWriteJSONDeterministicAndNoHTMLEscape(t *testing.T) {
	var buf bytes.Buffer
	env := dispatch.Envelope{
		Command: "status",
		OK:      true,
		Data: map[string]any{
			"compare": "a < b && c > d",
			"count":   2,
		},
		DispatchHint: &dispatch.Hint{
			Role:            "reviewer",
			Scope:           []string{"internal/config"},
			Rules:           []string{"docs/rules/cr.md"},
			TrustBoundaries: []string{"cli-args"},
			ReadOnly:        true,
			Agents: []dispatch.AgentPref{
				{Harness: "codex", Model: "gpt-5", Effort: "high"},
			},
			DisclosureRule: "disclose single-agent fallback if unavailable",
		},
		Warnings: []string{"target ref missing"},
	}

	if err := dispatch.WriteJSON(&buf, env); err != nil {
		t.Fatalf("WriteJSON failed: %v", err)
	}
	raw := buf.String()
	if strings.Contains(raw, `\u003c`) || strings.Contains(raw, `\u003e`) || strings.Contains(raw, `\u0026`) {
		t.Fatalf("WriteJSON unexpectedly HTML-escaped output:\n%s", raw)
	}

	var decoded map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, raw)
	}
	if decoded["schema_version"] != dispatch.SchemaVersion {
		t.Errorf("schema_version = %v, want %q", decoded["schema_version"], dispatch.SchemaVersion)
	}
	if decoded["command"] != "status" || decoded["ok"] != true {
		t.Errorf("unexpected envelope header: %+v", decoded)
	}
	hintMap, _ := decoded["dispatch_hint"].(map[string]any)
	if hintMap == nil || hintMap["rules"] == nil || hintMap["trust_boundaries"] == nil {
		t.Fatalf("expected rules and trust_boundaries serialized, got %+v", decoded["dispatch_hint"])
	}

	// Explicit schema version is preserved and empty optional hint fields are omitted.
	var buf2 bytes.Buffer
	env2 := dispatch.Envelope{
		SchemaVersion: "custom.v4",
		Command:       "status",
		OK:            true,
		Data:          map[string]any{},
		DispatchHint:  &dispatch.Hint{Role: "clarify", ReadOnly: true},
	}
	if err := dispatch.WriteJSON(&buf2, env2); err != nil {
		t.Fatalf("WriteJSON(custom) failed: %v", err)
	}
	if !strings.Contains(buf2.String(), `"schema_version": "custom.v4"`) {
		t.Errorf("expected custom schema_version preserved, got:\n%s", buf2.String())
	}
	if strings.Contains(buf2.String(), `"rules"`) || strings.Contains(buf2.String(), `"trust_boundaries"`) ||
		strings.Contains(buf2.String(), `"source_worktree"`) || strings.Contains(buf2.String(), `"worktree_path"`) ||
		strings.Contains(buf2.String(), `"followup_args"`) || strings.Contains(buf2.String(), `"followup_command"`) {
		t.Errorf("expected empty optional hint fields omitted, got:\n%s", buf2.String())
	}

	var buf3 bytes.Buffer
	env3 := dispatch.Envelope{
		Command: "start",
		OK:      true,
		Data:    map[string]any{},
		DispatchHint: &dispatch.Hint{
			Role:            "post_start",
			Rules:           []string{".mdf/hooks/post-start.md"},
			SourceWorktree:  "/repo",
			WorktreePath:    "/repo-worktrees/feat-a",
			FollowupArgs:    []string{"fix", "--once"},
			FollowupCommand: "mdf fix --once",
		},
	}
	if err := dispatch.WriteJSON(&buf3, env3); err != nil {
		t.Fatalf("WriteJSON(post_start) failed: %v", err)
	}
	for _, want := range []string{`"source_worktree": "/repo"`, `"worktree_path": "/repo-worktrees/feat-a"`, `"followup_args"`, `"followup_command": "mdf fix --once"`} {
		if !strings.Contains(buf3.String(), want) {
			t.Errorf("expected %s in post_start envelope, got:\n%s", want, buf3.String())
		}
	}
}

func TestWriteJSONErrors(t *testing.T) {
	t.Run("unencodable payload returns error", func(t *testing.T) {
		var buf bytes.Buffer
		err := dispatch.WriteJSON(&buf, dispatch.Envelope{
			Command: "status",
			OK:      true,
			Data:    make(chan int),
		})
		if err == nil {
			t.Fatal("expected JSON encoding error, got nil")
		}
		if buf.Len() != 0 {
			t.Errorf("expected no partial write on encode error, got %q", buf.String())
		}
	})

	t.Run("writer failure propagates raw error", func(t *testing.T) {
		want := errors.New("broken pipe")
		err := dispatch.WriteJSON(failingWriter{err: want}, dispatch.Envelope{
			Command: "status",
			OK:      true,
			Data:    map[string]any{"x": 1},
		})
		if !errors.Is(err, want) {
			t.Fatalf("WriteJSON error = %v, want %v", err, want)
		}
	})
}
