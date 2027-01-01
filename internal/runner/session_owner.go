package runner

import (
	"os"
	"slices"
	"strings"
)

// SessionHarness is one row of the harness session table: the variable in which
// an agent harness names the session a command runs in, and the prefix that
// makes it an AIRA identity.
type SessionHarness struct {
	// Name is also the harness's process name (comm). The memory watchdog spares
	// processes by it, but not a helper with another name (OpenCode's
	// opencode.exe server).
	Name    string
	Prefix  string
	EnvVars []string
	// idPrefix starts this harness's generated session ids when they are not
	// UUIDs.
	idPrefix string
}

// sessionHarnesses is the ONE table of harness session variables. The message
// board (core.ResolveBoardIdentity) and the confine owner chain both read it, so
// one agent session is one identity on both. Table order is precedence: a
// session nested inside another harness's (which inherits the outer variable)
// takes the earlier row, and Claude first keeps every existing cc- owner as it
// was.
//
// The values are ENVIRONMENT-SUPPLIED: a caller can set them, so they name a
// session for cooperation and never authenticate it.
//
// covers: AIRA-410
var sessionHarnesses = []SessionHarness{
	{Name: "claude", Prefix: ConfineSessionOwnerPrefix, EnvVars: []string{"CLAUDE_CODE_SESSION_ID"}},
	{Name: "agy", Prefix: "agy-", EnvVars: []string{"ANTIGRAVITY_CONVERSATION_ID"}},
	{Name: "codex", Prefix: "codex-", EnvVars: []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID"}},
	{Name: "opencode", Prefix: "oc-", EnvVars: []string{"OPENCODE_SESSION_ID"}, idPrefix: "ses_"},
}

// SessionHarnesses returns the harness session table in precedence order.
func SessionHarnesses() []SessionHarness { return slices.Clone(sessionHarnesses) }

// UnknownHarness is the harness kind of a process no table variable names.
const UnknownHarness = "unknown"

// IsSessionHarness reports whether name is a harness in the table.
func IsSessionHarness(name string) bool {
	return slices.ContainsFunc(sessionHarnesses, func(harness SessionHarness) bool { return harness.Name == name })
}

// SessionHarnessKindFromEnv names the harness this process runs under: the first
// table row with a usable session variable, else UnknownHarness. It returns the
// kind only, never the session id.
//
// covers: AIRA-418
func SessionHarnessKindFromEnv() string {
	for _, harness := range sessionHarnesses {
		for _, variable := range harness.EnvVars {
			if _, ok := FormatSessionIdentity(harness.Prefix, os.Getenv(variable)); ok {
				return harness.Name
			}
		}
	}
	return UnknownHarness
}

// SessionHarnessOf names the harness whose prefix identity carries, else
// UnknownHarness: a name that somebody chose says nothing about its harness.
//
// covers: AIRA-436
func SessionHarnessOf(identity string) string {
	for _, harness := range sessionHarnesses {
		if strings.HasPrefix(identity, harness.Prefix) {
			return harness.Name
		}
	}
	return UnknownHarness
}

// FormatSessionIdentity formats a harness session id as `<prefix><sanitized>`,
// truncated to the identity bound and valid under ValidateConfineIdentity. A
// value with nothing usable in it returns ok=false. A canonical Claude session
// id is kept exactly.
func FormatSessionIdentity(prefix, raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if prefix == ConfineSessionOwnerPrefix {
		if owner, ok := ConfineSessionOwner(trimmed); ok {
			return owner, true
		}
	}
	var b strings.Builder
	hasAlphaNum := false
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			hasAlphaNum = true
			b.WriteRune(r)
			continue
		}
		if r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('-')
	}
	if !hasAlphaNum {
		return "", false
	}
	sanitized := strings.Trim(b.String(), "-.")
	if sanitized == "" {
		return "", false
	}
	candidate := prefix + sanitized
	if len(candidate) > maxConfineIdentityLen {
		candidate = candidate[:maxConfineIdentityLen]
	}
	if err := ValidateConfineIdentity(candidate); err != nil {
		return "", false
	}
	return candidate, true
}

// ConfineSessionOwnerFromEnv is the confine owner chain's agent-session step:
// the first variable in the table that yields a usable owner. Two rules are
// stricter than the board's. A Claude value must be a canonical session id
// (AIRA-313), and an owner too long for a scope id is skipped rather than
// truncated, because truncation could make two sessions one owner.
//
// covers: AIRA-410
func ConfineSessionOwnerFromEnv() (string, bool) {
	for _, harness := range sessionHarnesses {
		for _, variable := range harness.EnvVars {
			var owner string
			var ok bool
			if harness.Prefix == ConfineSessionOwnerPrefix {
				owner, ok = ConfineSessionOwner(os.Getenv(variable))
			} else {
				owner, ok = FormatSessionIdentity(harness.Prefix, os.Getenv(variable))
			}
			if ok && len(owner) <= maxConfineOwnerLen {
				return owner, true
			}
		}
	}
	return "", false
}

// ShortConfineSessionOwner reports whether owner is a generated session owner (a
// table prefix followed by the harness's own id shape) and returns its short
// display form. A human-chosen owner that merely starts with a prefix (e.g.
// "cc-deploy") is not one. A Claude owner keeps its first 8 id characters; the
// others keep their last 8, because their ids start with a timestamp that
// sessions started close together share.
func ShortConfineSessionOwner(owner string) (string, bool) {
	for _, harness := range sessionHarnesses {
		id, ok := strings.CutPrefix(owner, harness.Prefix)
		if !ok {
			continue
		}
		if !isCanonicalLowerUUID(id) && (harness.idPrefix == "" || !strings.HasPrefix(id, harness.idPrefix) || len(id) < len(harness.idPrefix)+8) {
			return "", false
		}
		if harness.Prefix == ConfineSessionOwnerPrefix {
			return harness.Prefix + id[:8], true
		}
		return harness.Prefix + id[len(id)-8:], true
	}
	return "", false
}

// IsSessionName reports whether name is the one that the harness session id
// gives, so that a wake for name can go to that session. A Codex id must be a
// UUID as well: codex also takes a thread name where it takes an id.
//
// covers: AIRA-435
func IsSessionName(harness, id, name string) bool {
	derived, ok := SessionName(harness, id)
	return ok && derived == name && (harness != "codex" || isCanonicalLowerUUID(id))
}

// SessionName returns the name that a harness session id gives.
func SessionName(harness, id string) (string, bool) {
	for _, h := range sessionHarnesses {
		if h.Name == harness {
			return FormatSessionIdentity(h.Prefix, id)
		}
	}
	return "", false
}
