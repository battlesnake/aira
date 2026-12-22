package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// IntelConfig holds the optional top-level "intel" block in .aira/config.
// All fields are optional; repositories without an "intel" block continue to
// load with zero behavior change.
type IntelConfig struct {
	Languages    []string              `json:"languages,omitempty"`
	ExcludeGlobs []string              `json:"exclude_globs,omitempty"`
	UnitGlobs    []IntelUnitGlob       `json:"unit_globs,omitempty"`
	Citations    *IntelCitationsConfig `json:"citations,omitempty"`
	Docs         *IntelDocsConfig      `json:"docs,omitempty"`
	Plugins      *IntelPluginsConfig   `json:"plugins,omitempty"`
	Checkers     map[string][]string   `json:"checkers,omitempty"`
	GPU          *IntelGPUConfig       `json:"gpu,omitempty"`
}

// IntelUnitGlob maps a glob pattern to a logical architectural unit kind
// (e.g. "service", "step", "gateway", "contract", "lib").
type IntelUnitGlob struct {
	Kind string `json:"kind"`
	Glob string `json:"glob"`
}

// IntelCitationsConfig configures covers/verifies traceability regexes.
type IntelCitationsConfig struct {
	CoversRegex   string `json:"covers_regex,omitempty"`
	VerifiesRegex string `json:"verifies_regex,omitempty"`
}

// IntelDocsConfig configures documentation ranking weights and index files.
type IntelDocsConfig struct {
	Weights    []IntelDocWeight `json:"weights,omitempty"`
	IndexFiles []string         `json:"index_files,omitempty"`
}

// IntelDocWeight assigns a ranking weight and optional retired marker to a
// documentation glob.
type IntelDocWeight struct {
	Glob    string `json:"glob"`
	Weight  uint32 `json:"weight"`
	Retired bool   `json:"retired,omitempty"`
}

// IntelPluginsConfig configures optional short-lived JSON-stdio repo plugins.
type IntelPluginsConfig struct {
	Edges      []string `json:"edges,omitempty"`
	Impact     []string `json:"impact,omitempty"`
	LogParsers []string `json:"log_parsers,omitempty"`
}

// IntelGPUConfig configures the optional localhost GPU inference/embedding
// sidecar used by aira_scout.
type IntelGPUConfig struct {
	LLMURL          string `json:"llm_url,omitempty"`
	EmbedURL        string `json:"embed_url,omitempty"`
	VRAMBudget      string `json:"vram_budget,omitempty"`
	MaxSlots        int    `json:"max_slots,omitempty"`
	ScoutTimeoutMS  uint64 `json:"scout_timeout_ms,omitempty"`
	MaxOutputTokens uint32 `json:"max_output_tokens,omitempty"`
}

func validateIntelRaw(raw json.RawMessage) error {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil
	}
	var intelMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &intelMap); err != nil {
		return errors.New("E_CONFIG_INVALID: intel must be a JSON object")
	}
	if err := rejectUnknownJSONFields(intelMap, "intel", map[string]bool{
		"languages":     true,
		"exclude_globs": true,
		"unit_globs":    true,
		"citations":     true,
		"docs":          true,
		"plugins":       true,
		"checkers":      true,
		"gpu":           true,
	}); err != nil {
		return err
	}
	if v, ok := intelMap["languages"]; ok {
		if err := checkJSONStringSlice(v, "intel.languages"); err != nil {
			return err
		}
	}
	if v, ok := intelMap["exclude_globs"]; ok {
		if err := checkJSONStringSlice(v, "intel.exclude_globs"); err != nil {
			return err
		}
	}
	if v, ok := intelMap["unit_globs"]; ok && !isJSONNull(v) {
		var items []json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return errors.New("E_CONFIG_INVALID: intel.unit_globs must be an array")
		}
		for i, item := range items {
			itemPath := fmt.Sprintf("intel.unit_globs[%d]", i)
			if isJSONNull(item) {
				return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", itemPath)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(item, &m); err != nil {
				return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", itemPath)
			}
			if err := rejectUnknownJSONFields(m, itemPath, map[string]bool{"kind": true, "glob": true}); err != nil {
				return err
			}
			if f, has := m["kind"]; has {
				if err := checkJSONString(f, itemPath+".kind"); err != nil {
					return err
				}
			}
			if f, has := m["glob"]; has {
				if err := checkJSONString(f, itemPath+".glob"); err != nil {
					return err
				}
			}
		}
	}
	if v, ok := intelMap["citations"]; ok && !isJSONNull(v) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil {
			return errors.New("E_CONFIG_INVALID: intel.citations must be a JSON object")
		}
		if err := rejectUnknownJSONFields(m, "intel.citations", map[string]bool{
			"covers_regex":   true,
			"verifies_regex": true,
		}); err != nil {
			return err
		}
		if f, has := m["covers_regex"]; has {
			if err := checkJSONString(f, "intel.citations.covers_regex"); err != nil {
				return err
			}
		}
		if f, has := m["verifies_regex"]; has {
			if err := checkJSONString(f, "intel.citations.verifies_regex"); err != nil {
				return err
			}
		}
	}
	if v, ok := intelMap["docs"]; ok && !isJSONNull(v) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil {
			return errors.New("E_CONFIG_INVALID: intel.docs must be a JSON object")
		}
		if err := rejectUnknownJSONFields(m, "intel.docs", map[string]bool{
			"weights":     true,
			"index_files": true,
		}); err != nil {
			return err
		}
		if f, has := m["index_files"]; has {
			if err := checkJSONStringSlice(f, "intel.docs.index_files"); err != nil {
				return err
			}
		}
		if weightsRaw, has := m["weights"]; has && !isJSONNull(weightsRaw) {
			var weights []json.RawMessage
			if err := json.Unmarshal(weightsRaw, &weights); err != nil {
				return errors.New("E_CONFIG_INVALID: intel.docs.weights must be an array")
			}
			for i, wRaw := range weights {
				wPath := fmt.Sprintf("intel.docs.weights[%d]", i)
				if isJSONNull(wRaw) {
					return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", wPath)
				}
				var wm map[string]json.RawMessage
				if err := json.Unmarshal(wRaw, &wm); err != nil {
					return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", wPath)
				}
				if err := rejectUnknownJSONFields(wm, wPath, map[string]bool{
					"glob":    true,
					"weight":  true,
					"retired": true,
				}); err != nil {
					return err
				}
				if f, ok := wm["glob"]; ok {
					if err := checkJSONString(f, wPath+".glob"); err != nil {
						return err
					}
				}
			}
		}
	}
	if v, ok := intelMap["plugins"]; ok && !isJSONNull(v) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil {
			return errors.New("E_CONFIG_INVALID: intel.plugins must be a JSON object")
		}
		if err := rejectUnknownJSONFields(m, "intel.plugins", map[string]bool{
			"edges":       true,
			"impact":      true,
			"log_parsers": true,
		}); err != nil {
			return err
		}
		for _, field := range []string{"edges", "impact", "log_parsers"} {
			if f, has := m[field]; has {
				if err := checkJSONStringSlice(f, "intel.plugins."+field); err != nil {
					return err
				}
			}
		}
	}
	if v, ok := intelMap["checkers"]; ok && !isJSONNull(v) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil {
			return errors.New("E_CONFIG_INVALID: intel.checkers must be a JSON object")
		}
		for _, k := range sortedKeys(m) {
			if err := checkJSONStringSlice(m[k], "intel.checkers."+k); err != nil {
				return err
			}
		}
	}
	if v, ok := intelMap["gpu"]; ok && !isJSONNull(v) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil {
			return errors.New("E_CONFIG_INVALID: intel.gpu must be a JSON object")
		}
		if err := rejectUnknownJSONFields(m, "intel.gpu", map[string]bool{
			"llm_url":           true,
			"embed_url":         true,
			"vram_budget":       true,
			"max_slots":         true,
			"scout_timeout_ms":  true,
			"max_output_tokens": true,
		}); err != nil {
			return err
		}
		for _, field := range []string{"llm_url", "embed_url", "vram_budget"} {
			if f, has := m[field]; has {
				if err := checkJSONString(f, "intel.gpu."+field); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateIntelConfig(cfg *IntelConfig) error {
	if cfg == nil {
		return nil
	}
	for i, lang := range cfg.Languages {
		if strings.TrimSpace(lang) == "" {
			return fmt.Errorf("E_CONFIG_INVALID: intel.languages[%d] must not be empty", i)
		}
	}
	for i, glob := range cfg.ExcludeGlobs {
		if strings.TrimSpace(glob) == "" {
			return fmt.Errorf("E_CONFIG_INVALID: intel.exclude_globs[%d] must not be empty", i)
		}
	}
	for i, unit := range cfg.UnitGlobs {
		if strings.TrimSpace(unit.Kind) == "" {
			return fmt.Errorf("E_CONFIG_INVALID: intel.unit_globs[%d].kind must not be empty", i)
		}
		if strings.TrimSpace(unit.Glob) == "" {
			return fmt.Errorf("E_CONFIG_INVALID: intel.unit_globs[%d].glob must not be empty", i)
		}
	}
	if cfg.Citations != nil {
		if cfg.Citations.CoversRegex != "" {
			if _, err := regexp.Compile(cfg.Citations.CoversRegex); err != nil {
				return fmt.Errorf("E_CONFIG_INVALID: intel.citations.covers_regex: %w", err)
			}
		}
		if cfg.Citations.VerifiesRegex != "" {
			if _, err := regexp.Compile(cfg.Citations.VerifiesRegex); err != nil {
				return fmt.Errorf("E_CONFIG_INVALID: intel.citations.verifies_regex: %w", err)
			}
		}
	}
	if cfg.Docs != nil {
		for i, w := range cfg.Docs.Weights {
			if strings.TrimSpace(w.Glob) == "" {
				return fmt.Errorf("E_CONFIG_INVALID: intel.docs.weights[%d].glob must not be empty", i)
			}
		}
		for i, f := range cfg.Docs.IndexFiles {
			if strings.TrimSpace(f) == "" {
				return fmt.Errorf("E_CONFIG_INVALID: intel.docs.index_files[%d] must not be empty", i)
			}
		}
	}
	if cfg.Plugins != nil {
		for _, pair := range []struct {
			name string
			argv []string
		}{
			{"edges", cfg.Plugins.Edges},
			{"impact", cfg.Plugins.Impact},
			{"log_parsers", cfg.Plugins.LogParsers},
		} {
			for i, tok := range pair.argv {
				if strings.TrimSpace(tok) == "" {
					return fmt.Errorf("E_CONFIG_INVALID: intel.plugins.%s[%d] must not be empty", pair.name, i)
				}
			}
		}
	}
	for name, argv := range cfg.Checkers {
		if strings.TrimSpace(name) == "" {
			return errors.New("E_CONFIG_INVALID: intel.checkers key must not be empty")
		}
		if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
			return fmt.Errorf("E_CONFIG_INVALID: intel.checkers.%s must declare a non-empty command", name)
		}
	}
	if cfg.GPU != nil {
		for _, pair := range []struct {
			field string
			url   string
		}{
			{"intel.gpu.llm_url", cfg.GPU.LLMURL},
			{"intel.gpu.embed_url", cfg.GPU.EmbedURL},
		} {
			if pair.url != "" && !isLoopbackHTTPURL(pair.url) {
				return fmt.Errorf("E_CONFIG_INVALID: %s must be a localhost/127.0.0.1 HTTP URL (got %q)", pair.field, pair.url)
			}
		}
		if cfg.GPU.MaxSlots < 0 {
			return errors.New("E_CONFIG_INVALID: intel.gpu.max_slots must be non-negative")
		}
		if cfg.GPU.MaxOutputTokens > 8192 {
			return fmt.Errorf("E_CONFIG_INVALID: intel.gpu.max_output_tokens must be <= 8192 (got %d)", cfg.GPU.MaxOutputTokens)
		}
	}
	return nil
}

// isLoopbackHTTPURL matches Rust's intel_proto::config::is_loopback_http_url so
// Go config validation fails closed on non-loopback GPU URLs before spawning or
// contacting any external host.
func isLoopbackHTTPURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return false
	}
	rest, ok := strings.CutPrefix(trimmed, "http://")
	if !ok {
		return false
	}
	authority := rest
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		authority = rest[:idx]
	}
	if authority == "" || strings.Contains(authority, "@") {
		return false
	}
	var host, port string
	hasPort := false
	if after, isBracketed := strings.CutPrefix(authority, "["); isBracketed {
		ipv6, tail, closed := strings.Cut(after, "]")
		if !closed {
			return false
		}
		host = ipv6
		if tail != "" {
			p, colon := strings.CutPrefix(tail, ":")
			if !colon {
				return false
			}
			port = p
			hasPort = true
		}
	} else if h, p, colon := strings.Cut(authority, ":"); colon {
		host = h
		port = p
		hasPort = true
	} else {
		host = authority
	}
	if hasPort {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}
