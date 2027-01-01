package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// CodexWake is how the daemon reaches Codex: its own environment has neither the
// PATH nor the CODEX_HOME of the shell the owner uses. The installer records it
// with the Codex board hook.
//
// covers: AIRA-435
type CodexWake struct {
	Binary string `json:"binary"`
	// Home is CODEX_HOME, empty for Codex's default.
	Home string `json:"codex_home,omitempty"`
}

// CodexWakePathFor names the record inside an XDG state home.
func CodexWakePathFor(stateHome string) string {
	return filepath.Join(stateHome, "aira", "codex-wake.json")
}

// ReadCodexWake reports ok=false when no usable codex is recorded.
func ReadCodexWake(path string) (CodexWake, bool) {
	var rec CodexWake
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &rec) != nil {
		return CodexWake{}, false
	}
	return rec, filepath.IsAbs(rec.Binary)
}
