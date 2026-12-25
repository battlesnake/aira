package app

import (
	"bytes"
	"encoding/json"
	"errors"
)

// validateIntelRaw checks only that an optional top-level "intel" entry in
// .aira/config (when present) is a JSON object `{...}`. Detailed schema
// validation of `"intel"` lives exclusively in `aira-intel` (`doctor`/`sync`)
// so additive `aira-intel` keys never break core `aira` commands.
func validateIntelRaw(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		return errors.New("E_CONFIG_INVALID: intel must be a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return errors.New("E_CONFIG_INVALID: intel must be a JSON object")
	}
	return nil
}
