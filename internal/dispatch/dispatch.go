package dispatch

import (
	"bytes"
	"encoding/json"
	"io"
)

// SchemaVersion is the fixed JSON envelope schema version for MDF v4 CLI outputs.
const SchemaVersion = "mdf.v4"

// AgentPref is a minimal passive recommendation for host agent dispatch.
type AgentPref struct {
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Effort  string `json:"effort,omitempty"`
}

// Hint describes a passive dispatch hint emitted by the CLI for the host agent.
type Hint struct {
	Role            string      `json:"role"`
	Scope           []string    `json:"scope,omitempty"`
	Rules           []string    `json:"rules,omitempty"`
	TrustBoundaries []string    `json:"trust_boundaries,omitempty"`
	SourceWorktree  string      `json:"source_worktree,omitempty"`
	WorktreePath    string      `json:"worktree_path,omitempty"`
	FollowupArgs    []string    `json:"followup_args,omitempty"`
	FollowupCommand string      `json:"followup_command,omitempty"`
	ReadOnly        bool        `json:"read_only"`
	Agents          []AgentPref `json:"agents,omitempty"`
	DisclosureRule  string      `json:"disclosure_rule,omitempty"`
}

// Envelope is the deterministic JSON output wrapper emitted by MDF v4 commands.
type Envelope struct {
	SchemaVersion string   `json:"schema_version"`
	Command       string   `json:"command"`
	OK            bool     `json:"ok"`
	Data          any      `json:"data"`
	DispatchHint  *Hint    `json:"dispatch_hint,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

// WriteJSON encodes env into deterministic indented JSON (without HTML escaping)
// in memory before writing to w in a single write call.
func WriteJSON(w io.Writer, env Envelope) error {
	if env.SchemaVersion == "" {
		env.SchemaVersion = SchemaVersion
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(env); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}
