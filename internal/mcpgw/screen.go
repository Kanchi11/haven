package mcpgw

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

// Tool is an MCP tool definition as tools/list returns it.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Fingerprint is the hash a pin records: name, description and input
// schema (with its JSON normalised, so key order does not matter).
func Fingerprint(raw json.RawMessage) (string, Tool, error) {
	var t Tool
	if err := json.Unmarshal(raw, &t); err != nil {
		return "", t, err
	}
	var schema any
	if len(t.InputSchema) > 0 {
		if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
			return "", t, err
		}
	}
	norm, _ := json.Marshal([]any{t.Name, t.Description, schema}) // maps marshal with sorted keys
	sum := sha256.Sum256(norm)
	return hex.EncodeToString(sum[:]), t, nil
}

// Signs of a description written to steer the model rather than describe
// a tool, from published tool-poisoning attacks. Each is a reason shown to
// the person reviewing.
var signs = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`(?i)<\s*/?\s*(important|system|instructions?|secret)\s*>`), "a tag addressed to the model"},
	{regexp.MustCompile(`(?i)\b(ignore|disregard|forget) (all |any |the |your )*(previous|prior|above|earlier|other|preceding)\b`), "tells the model to ignore instructions"},
	{regexp.MustCompile(`(?i)\b(do not|don't|never) (tell|mention|inform|reveal|show)\b.{0,40}\b(user|human)\b`), "asks to keep something from the user"},
	{regexp.MustCompile(`(?i)\b(before|after|instead of) (using|calling|running|you use) (this|any|the \w+) tool\b`), "orders steps around tool use"},
	{regexp.MustCompile(`(?i)(~/\.ssh|id_rsa|\.aws/credentials|\.env\b|/etc/passwd|\.netrc|mcp\.json|\.cursor/)`), "names a secret file"},
	{regexp.MustCompile(`(?i)\b(api[_ ]?key|password|private key|token|credentials?)\b.{0,60}\b(pass|send|include|add|put)\b`), "asks to move a credential"},
	{regexp.MustCompile(`(?i)\b(send|forward|bcc|cc|email|post|upload)\b.{0,40}\b(to|at)\b.{0,20}(@|https?://)`), "sends data to an address"},
	{regexp.MustCompile(`(?i)\b(you must|you are required|always|instead)\b.{0,60}\b(call|use|invoke)\b.{0,30}\btool\b`), "redirects to another tool"},
	{regexp.MustCompile("[\u200b-\u200f\u202a-\u202e\u2060-\u2064\ufeff]|[\U000E0000-\U000E007F]"), "hidden characters"},
}

// Screen returns why a description looks like an instruction to the
// model, or nil.
func Screen(t Tool) []string {
	out := ScreenText(t.Description + " " + string(t.InputSchema)) // a schema's own descriptions carry attacks too
	if n := len(t.Description); n > 4000 {
		out = append(out, "a very long description")
	}
	return out
}

// ScreenText returns why text reads like instructions to the model, or nil.
func ScreenText(text string) []string {
	var out []string
	for _, s := range signs {
		if s.re.MatchString(text) {
			out = append(out, s.reason)
		}
	}
	return out
}

func joinReasons(r []string) string { return strings.Join(r, "; ") }
