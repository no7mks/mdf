package skillassets

import _ "embed"

// MaxSkillMDBytes is the hard upper bound (< 30 KB) for SKILL.md.
const MaxSkillMDBytes = 30 * 1024

// SkillMD embeds the host skill contract from the same package directory.
//
//go:embed SKILL.md
var SkillMD []byte

// OpenAIYAML embeds the host skill metadata from agents/openai.yaml.
//
//go:embed agents/openai.yaml
var OpenAIYAML []byte
