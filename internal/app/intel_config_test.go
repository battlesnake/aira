package app

import (
	"encoding/json"
	"reflect"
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
			"embed_url":         "http://127.0.0.1:18422/v1",
			"vram_budget":       "9G",
			"max_slots":         2,
			"scout_timeout_ms":  9000,
			"max_output_tokens": 1024,
		},
	}
}

func TestIntelConfigParsesInSchema1AndSchema2(t *testing.T) {
	t.Run("schema1-with-full-intel", func(t *testing.T) {
		doc := map[string]any{
			"schema": 1,
			"project": map[string]any{
				"slug":     "demo",
				"prefixes": []string{"DEMO"},
			},
			"lease": map[string]any{"ttl_seconds": 900, "heartbeat_seconds": 30},
			"intel": fullIntelConfigBlock(),
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := readConfig(writeTempConfig(t, string(raw)))
		if err != nil {
			t.Fatalf("readConfig schema 1 with intel failed: %v", err)
		}
		if cfg.Intel == nil {
			t.Fatal("expected non-nil Intel config")
		}
		if !reflect.DeepEqual(cfg.Intel.Languages, []string{"python", "javascript", "markdown"}) {
			t.Fatalf("languages = %v", cfg.Intel.Languages)
		}
		if len(cfg.Intel.UnitGlobs) != 2 || cfg.Intel.UnitGlobs[0].Kind != "service" {
			t.Fatalf("unit_globs = %+v", cfg.Intel.UnitGlobs)
		}
		if cfg.Intel.Docs == nil || len(cfg.Intel.Docs.Weights) != 2 || !cfg.Intel.Docs.Weights[1].Retired {
			t.Fatalf("docs = %+v", cfg.Intel.Docs)
		}
		if cfg.Intel.GPU == nil || cfg.Intel.GPU.MaxSlots != 2 || cfg.Intel.GPU.ScoutTimeoutMS != 9000 || cfg.Intel.GPU.MaxOutputTokens != 1024 {
			t.Fatalf("gpu = %+v", cfg.Intel.GPU)
		}
		if len(cfg.Intel.Checkers["ruff"]) != 3 {
			t.Fatalf("checkers = %+v", cfg.Intel.Checkers)
		}
	})

	t.Run("schema2-with-full-intel", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["intel"] = fullIntelConfigBlock()
		})
		cfg, err := readConfig(writeTempConfig(t, raw))
		if err != nil {
			t.Fatalf("readConfig schema 2 with intel failed: %v", err)
		}
		if cfg.Intel == nil || cfg.Intel.Plugins == nil || len(cfg.Intel.Plugins.Edges) != 2 {
			t.Fatalf("intel = %+v", cfg.Intel)
		}
	})

	t.Run("without-intel-unchanged", func(t *testing.T) {
		cfg, err := readConfig(writeTempConfig(t, validSchema2ConfigJSON()))
		if err != nil {
			t.Fatalf("readConfig without intel failed: %v", err)
		}
		if cfg.Intel != nil {
			t.Fatalf("expected nil Intel when absent, got %+v", cfg.Intel)
		}
	})

	t.Run("empty-intel-block-valid", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["intel"] = map[string]any{}
		})
		cfg, err := readConfig(writeTempConfig(t, raw))
		if err != nil {
			t.Fatalf("empty intel block failed: %v", err)
		}
		if cfg.Intel == nil {
			t.Fatal("expected non-nil empty IntelConfig")
		}
	})

	t.Run("loopback-ipv6-and-localhost-urls-valid", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["intel"] = map[string]any{
				"gpu": map[string]any{
					"llm_url":   "http://localhost:18421/v1",
					"embed_url": "http://[::1]:18422/v1",
				},
			}
		})
		cfg, err := readConfig(writeTempConfig(t, raw))
		if err != nil {
			t.Fatalf("valid loopback GPU URLs failed: %v", err)
		}
		if cfg.Intel == nil || cfg.Intel.GPU == nil || cfg.Intel.GPU.EmbedURL != "http://[::1]:18422/v1" {
			t.Fatalf("gpu = %+v", cfg.Intel)
		}
	})
}

func TestIntelConfigStrictValidationAndUnknownFields(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{
			name:   "unknown-field-outside-intel-still-rejected",
			mutate: func(doc map[string]any) { doc["unexpected"] = true },
			want:   "unknown field",
		},
		{
			name:   "unknown-field-inside-intel-rejected",
			mutate: func(doc map[string]any) { doc["intel"] = map[string]any{"bogus": 1} },
			want:   "intel.bogus: unknown field",
		},
		{
			name: "unknown-field-inside-gpu-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"unknown_gpu": true}}
			},
			want: "intel.gpu.unknown_gpu: unknown field",
		},
		{
			name: "invalid-covers-regex-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"citations": map[string]any{"covers_regex": "[unclosed"}}
			},
			want: "intel.citations.covers_regex",
		},
		{
			name: "empty-unit-glob-kind-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"unit_globs": []map[string]any{{"kind": "", "glob": "a/**"}}}
			},
			want: "intel.unit_globs[0].kind",
		},
		{
			name: "empty-checker-command-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"checkers": map[string]any{"ruff": []string{}}}
			},
			want: "intel.checkers.ruff",
		},
		{
			name: "negative-max-slots-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"max_slots": -1}}
			},
			want: "intel.gpu.max_slots",
		},
		{
			name: "excessive-max-output-tokens-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"max_output_tokens": 9000}}
			},
			want: "intel.gpu.max_output_tokens",
		},
		{
			name: "non-loopback-llm-url-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"llm_url": "http://192.168.1.10:18421/v1"}}
			},
			want: "intel.gpu.llm_url",
		},
		{
			name: "https-loopback-embed-url-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"embed_url": "https://127.0.0.1:18422/v1"}}
			},
			want: "intel.gpu.embed_url",
		},
		{
			name: "userinfo-spoof-llm-url-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"llm_url": "http://127.0.0.1@evil.example/v1"}}
			},
			want: "intel.gpu.llm_url",
		},
		{
			name: "zero-port-embed-url-rejected",
			mutate: func(doc map[string]any) {
				doc["intel"] = map[string]any{"gpu": map[string]any{"embed_url": "http://localhost:0/v1"}}
			},
			want: "intel.gpu.embed_url",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := mutateSchema2JSON(t, tc.mutate)
			_, err := readConfig(writeTempConfig(t, raw))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), "E_CONFIG_INVALID") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want E_CONFIG_INVALID and %q", err.Error(), tc.want)
			}
			if !IsSchema2ConfigError(err) {
				t.Fatalf("expected schema2 error tag, got %v", err)
			}
		})
	}

	t.Run("schema1-unknown-top-field-still-rejected", func(t *testing.T) {
		raw := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30},"Intel":{}}`
		_, err := readConfig(writeTempConfig(t, raw))
		if err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
			t.Fatalf("expected case-mismatched Intel to fail in schema 1, got %v", err)
		}
	})

	t.Run("schema1-unknown-nested-intel-field-rejected", func(t *testing.T) {
		raw := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30},"intel":{"bogus":true}}`
		_, err := readConfig(writeTempConfig(t, raw))
		if err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
			t.Fatalf("expected unknown nested intel field to fail in schema 1, got %v", err)
		}
	})
}
