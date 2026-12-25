package app

import (
	"encoding/json"
	"strings"
	"testing"
)

func fullIntelConfigBlock() map[string]any {
	return map[string]any{
		"languages":     []string{"python", "javascript", "markdown"},
		"exclude_globs": []string{"vendor/**", ".claude/worktrees/**"},
		"unit_globs": []map[string]any{
			{"kind": "service", "glob": "fastest_ee/services/*/**"},
			{"kind": "lib", "glob": "fastest_ee/libs/*/**"},
		},
		"citations": map[string]any{
			"covers_regex":   `\bcovers:\s*([A-Z]+-\d+(?:\s*,\s*[A-Z]+-\d+)*)`,
			"verifies_regex": `\bverifies:\s*([A-Z]+-\d+(?:\s*,\s*[A-Z]+-\d+)*)`,
		},
		"docs": map[string]any{
			"weights": []map[string]any{
				{"glob": "docs/MAP.md", "weight": 120},
				{"glob": "docs/retired/**", "weight": 5, "retired": true},
			},
			"index_files": []string{"docs/README.md", "docs/plans/README.md"},
		},
		"plugins": map[string]any{
			"edges":       []string{"python3", "scripts/intel_edges_plugin.py"},
			"impact":      []string{"python3", "scripts/intel_impact_plugin.py"},
			"log_parsers": []string{"python3", "scripts/intel_logs_plugin.py"},
		},
		"checkers": map[string]any{
			"ruff":    []string{"ruff", "check", "--output-format=json"},
			"pyright": []string{"pyright", "--outputjson"},
		},
		"gpu": map[string]any{
			"llm_url":           "http://127.0.0.1:18421/v1",
			"llm_model":         "qwen2.5-coder:7b",
			"embed_url":         "http://127.0.0.1:18422/v1",
			"embed_model":       "qwen3-embedding:0.6b",
			"vram_budget":       "9G",
			"max_slots":         2,
			"scout_timeout_ms":  9000,
			"max_output_tokens": 1024,
		},
	}
}

func TestIntelConfigOpaqueObjectInSchema1AndSchema2(t *testing.T) {
	t.Run("schema1-with-full-and-future-intel-keys", func(t *testing.T) {
		intel := fullIntelConfigBlock()
		intel["future_v4_setting"] = map[string]any{"enabled": true}
		doc := map[string]any{
			"schema": 1,
			"project": map[string]any{
				"slug":     "demo",
				"prefixes": []string{"DEMO"},
			},
			"lease": map[string]any{"ttl_seconds": 900, "heartbeat_seconds": 30},
			"intel": intel,
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := readConfig(writeTempConfig(t, string(raw)))
		if err != nil {
			t.Fatalf("readConfig schema 1 with opaque intel object failed: %v", err)
		}
		if len(cfg.Intel) == 0 {
			t.Fatal("expected non-empty raw Intel JSON object")
		}
		var decoded map[string]any
		if err := json.Unmarshal(cfg.Intel, &decoded); err != nil {
			t.Fatalf("unmarshal cfg.Intel: %v", err)
		}
		if _, ok := decoded["future_v4_setting"]; !ok {
			t.Fatalf("expected additive intel key to round-trip, got %v", decoded)
		}
	})

	t.Run("schema2-with-full-and-future-intel-keys", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			intel := fullIntelConfigBlock()
			intel["experimental_reranker"] = "bge-reranker-v2"
			doc["intel"] = intel
		})
		cfg, err := readConfig(writeTempConfig(t, raw))
		if err != nil {
			t.Fatalf("readConfig schema 2 with opaque intel object failed: %v", err)
		}
		if len(cfg.Intel) == 0 {
			t.Fatal("expected non-empty raw Intel JSON object")
		}
	})

	t.Run("without-intel-unchanged", func(t *testing.T) {
		cfg, err := readConfig(writeTempConfig(t, validSchema2ConfigJSON()))
		if err != nil {
			t.Fatalf("readConfig without intel failed: %v", err)
		}
		if len(cfg.Intel) != 0 {
			t.Fatalf("expected empty Intel when absent, got %s", string(cfg.Intel))
		}
	})

	t.Run("empty-intel-object-valid", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["intel"] = map[string]any{}
		})
		cfg, err := readConfig(writeTempConfig(t, raw))
		if err != nil {
			t.Fatalf("empty intel block failed: %v", err)
		}
		if strings.TrimSpace(string(cfg.Intel)) != "{}" {
			t.Fatalf("expected {}, got %s", string(cfg.Intel))
		}
	})
}

func TestIntelConfigRejectsNonObjectAndPreservesOuterStrictness(t *testing.T) {
	nonObjectCases := []struct {
		name  string
		value any
	}{
		{"null", nil},
		{"array", []any{"python"}},
		{"string", "enabled"},
		{"number", 42},
		{"boolean", true},
	}

	for _, tc := range nonObjectCases {
		t.Run("schema2-"+tc.name, func(t *testing.T) {
			raw := mutateSchema2JSON(t, func(doc map[string]any) {
				doc["intel"] = tc.value
			})
			_, err := readConfig(writeTempConfig(t, raw))
			if err == nil {
				t.Fatalf("expected E_CONFIG_INVALID for intel=%v, got nil", tc.value)
			}
			if !strings.Contains(err.Error(), "E_CONFIG_INVALID") || !strings.Contains(err.Error(), "intel must be a JSON object") {
				t.Fatalf("error = %q, want E_CONFIG_INVALID: intel must be a JSON object", err.Error())
			}
			if !IsSchema2ConfigError(err) {
				t.Fatalf("expected schema2 error tag, got %v", err)
			}
		})

		t.Run("schema1-"+tc.name, func(t *testing.T) {
			doc := map[string]any{
				"schema":  1,
				"project": map[string]any{"slug": "demo", "prefixes": []string{"DEMO"}},
				"lease":   map[string]any{"ttl_seconds": 900, "heartbeat_seconds": 30},
				"intel":   tc.value,
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			_, err = readConfig(writeTempConfig(t, string(raw)))
			if err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
				t.Fatalf("expected E_CONFIG_INVALID for schema1 intel=%v, got %v", tc.value, err)
			}
			if IsSchema2ConfigError(err) {
				t.Fatalf("schema1 error must not be tagged as schema2: %v", err)
			}
		})
	}

	t.Run("unknown-field-outside-intel-still-rejected-schema2", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["unexpected"] = true
		})
		_, err := readConfig(writeTempConfig(t, raw))
		if err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") || !strings.Contains(err.Error(), "unknown field") {
			t.Fatalf("expected unknown top-level field error, got %v", err)
		}
		if !IsSchema2ConfigError(err) {
			t.Fatalf("expected schema2 error tag, got %v", err)
		}
	})

	t.Run("schema1-case-mismatched-top-field-still-rejected", func(t *testing.T) {
		raw := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30},"Intel":{}}`
		_, err := readConfig(writeTempConfig(t, raw))
		if err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
			t.Fatalf("expected case-mismatched Intel to fail in schema 1, got %v", err)
		}
	})
}
