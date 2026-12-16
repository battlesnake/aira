package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"aira/internal/domain"
	"aira/internal/store"
)

// verifies: AIRA-393, AIRA-403

func validSchema2ConfigJSON() string {
	return `{
  "schema": 2,
  "project": {
    "slug": "fastest-ee",
    "id_prefix": "FEE",
    "test_reports": {},
    "compute": {},
    "commands": {}
  },
  "store": {
    "format": "entry-v1",
    "dir": "docs/ledger",
    "floors": {"FEESPEND": 81},
    "classes": [
      {
        "name": "backlog",
        "prefixes": ["BL", "FEESPEND"],
        "statuses": ["queued", "in-progress", "blocked", "deferred", "built", "partial", "done", "superseded", "dropped"],
        "dead": ["superseded", "dropped"],
        "default_status": "queued",
        "keys": [
          {"name": "sev", "type": "enum", "values": ["P0", "P1", "P2", "P3", "P4"]},
          {"name": "superseded_by", "type": "id"}
        ]
      },
      {
        "name": "requirement",
        "prefixes": ["IN", "UX", "VR"],
        "statuses": ["built", "partial", "designed", "planned", "boundary", "retired", "superseded"],
        "dead": ["superseded", "retired"],
        "keys": [
          {"name": "superseded_by", "type": "id"},
          {"name": "implemented_by", "type": "list"}
        ]
      }
    ]
  },
  "lease": {"ttl_seconds": 900, "heartbeat_seconds": 30},
  "run": {},
  "git": {}
}`
}

func mutateSchema2JSON(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(validSchema2ConfigJSON()), &doc); err != nil {
		t.Fatalf("unmarshal base schema 2 config: %v", err)
	}
	mutate(doc)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal mutated schema 2 config: %v", err)
	}
	return string(raw)
}

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

func TestConfigSchema2Validation(t *testing.T) {
	t.Run("valid-schema2-config-and-conformance-config", func(t *testing.T) {
		path := writeTempConfig(t, validSchema2ConfigJSON())
		cfg, err := readConfig(path)
		if err != nil {
			t.Fatalf("readConfig(valid schema 2): %v", err)
		}
		if cfg.Schema != 2 || cfg.Store == nil {
			t.Fatalf("got schema=%d store=%v, want schema=2 and non-nil store", cfg.Schema, cfg.Store)
		}
		if cfg.Project.Slug != "fastest-ee" || cfg.Project.IDPrefix != "FEE" {
			t.Fatalf("unexpected project: %+v", cfg.Project)
		}
		if cfg.Store.Format != domain.EntryFormatV1 || cfg.Store.Dir != "docs/ledger" {
			t.Fatalf("unexpected store header: %+v", cfg.Store)
		}
		if cfg.Store.Floors["FEESPEND"] != 81 {
			t.Fatalf("floors = %+v, want FEESPEND:81", cfg.Store.Floors)
		}
		if len(cfg.Store.Classes) != 2 || !reflect.DeepEqual(cfg.Store.Classes[0].Prefixes, []string{"BL", "FEESPEND"}) {
			t.Fatalf("unexpected classes: %+v", cfg.Store.Classes)
		}

		// Conformance suite config must also pass readConfig.
		conformancePath := filepath.Join("..", "..", "conformance", "entry-v1", "config.json")
		confCfg, err := readConfig(conformancePath)
		if err != nil {
			t.Fatalf("readConfig(conformance config): %v", err)
		}
		if confCfg.Schema != 2 || confCfg.Store == nil || confCfg.Store.Dir != "docs/ledger" {
			t.Fatalf("unexpected conformance config: %+v", confCfg)
		}
	})

	t.Run("accepts-dot-aira-ledger-dir", func(t *testing.T) {
		raw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["store"].(map[string]any)["dir"] = ".aira/ledger"
		})
		cfg, err := readConfig(writeTempConfig(t, raw))
		if err != nil {
			t.Fatalf(".aira/ledger should be accepted, got: %v", err)
		}
		if cfg.Store == nil || cfg.Store.Dir != ".aira/ledger" {
			t.Fatalf("got store=%+v", cfg.Store)
		}
	})

	t.Run("schema1-rejects-store-key", func(t *testing.T) {
		cases := map[string]string{
			"store object": `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"store":{"format":"entry-v1","dir":"docs/ledger","classes":[]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
			"store empty":  `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"store":{},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
			"store null":   `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"store":null,"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
		}
		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := readConfig(writeTempConfig(t, raw))
				if err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
					t.Fatalf("readConfig(%s) = %v, want E_CONFIG_INVALID", name, err)
				}
				if !strings.Contains(err.Error(), "store") {
					t.Fatalf("error %q does not mention store", err.Error())
				}
				if IsSchema2ConfigError(err) {
					t.Fatalf("schema-1 error must not satisfy IsSchema2ConfigError: %v", err)
				}
			})
		}

		// Direct struct validation also rejects Schema: 1 with non-nil Store.
		err := validateConfig(Config{
			Schema:  1,
			Project: ProjectConfig{Slug: "demo", Prefixes: []string{"DEMO"}},
			Store:   &domain.EntryStoreConfig{Format: "entry-v1", Dir: "docs/ledger"},
			Lease:   LeaseConfig{TTLSeconds: 900, HeartbeatSeconds: 30},
		})
		if err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") || IsSchema2ConfigError(err) {
			t.Fatalf("validateConfig(schema 1 with Store) = %v", err)
		}
	})

	t.Run("schema2-refusals-name-json-path-and-tag-schema2", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			wantPath string
		}{
			{
				name: "project-prefixes-nonempty",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["prefixes"] = []string{"BL"}
				}),
				wantPath: "project.prefixes",
			},
			{
				name: "project-prefixes-empty-array",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["prefixes"] = []string{}
				}),
				wantPath: "project.prefixes",
			},
			{
				name: "project-prefixes-null",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["prefixes"] = nil
				}),
				wantPath: "project.prefixes",
			},
			{
				name: "project-requirement-prefixes",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["requirement_prefixes"] = []string{"VR"}
				}),
				wantPath: "project.requirement_prefixes",
			},
			{
				name: "project-requirement-prefixes-null",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["requirement_prefixes"] = nil
				}),
				wantPath: "project.requirement_prefixes",
			},
			{
				name: "missing-store",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					delete(doc, "store")
				}),
				wantPath: "store",
			},
			{
				name: "null-store",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"] = nil
				}),
				wantPath: "store",
			},
			{
				name: "unknown-field-top-level",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["mystery"] = 1
				}),
				wantPath: "mystery",
			},
			{
				name: "unknown-field-project",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["mystery"] = 1
				}),
				wantPath: "project.mystery",
			},
			{
				name: "unknown-field-store",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["mystery"] = true
				}),
				wantPath: "store.mystery",
			},
			{
				name: "unknown-field-store-class",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					cls["mystery"] = true
				}),
				wantPath: "store.classes[0].mystery",
			},
			{
				name: "unknown-field-store-key",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					key := cls["keys"].([]any)[0].(map[string]any)
					key["mystery"] = "x"
				}),
				wantPath: "store.classes[0].keys[0].mystery",
			},
			{
				name: "bad-store-format",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["format"] = "entry-v2"
				}),
				wantPath: "store.format",
			},
			{
				name: "bare-dot-aira-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = ".aira"
				}),
				wantPath: "store.dir",
			},
			{
				name: "dot-aira-tickets-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = ".aira/tickets"
				}),
				wantPath: "store.dir",
			},
			{
				name: "dot-aira-requirements-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = ".aira/requirements/sub"
				}),
				wantPath: "store.dir",
			},
			{
				name: "dot-git-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = ".git/ledger"
				}),
				wantPath: "store.dir",
			},
			{
				name: "root-dot-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = "."
				}),
				wantPath: "store.dir",
			},
			{
				name: "escaping-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = "../outside"
				}),
				wantPath: "store.dir",
			},
			{
				name: "unclean-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = "docs/ledger/"
				}),
				wantPath: "store.dir",
			},
			{
				name: "quote-in-store-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = `docs/le"dger`
				}),
				wantPath: "store.dir",
			},
			{
				name: "colon-bang-in-store-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = "docs/:!x"
				}),
				wantPath: "store.dir",
			},
			{
				name: "space-in-store-dir",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["dir"] = "docs/my ledger"
				}),
				wantPath: "store.dir",
			},
			{
				name: "empty-classes",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["classes"] = []any{}
				}),
				wantPath: "store.classes",
			},
			{
				name: "reserved-blocked-by-key",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					keys := cls["keys"].([]any)
					cls["keys"] = append(keys, map[string]any{"name": "blocked_by", "type": "list"})
				}),
				wantPath: "store.classes[0].keys[2].name",
			},
			{
				name: "reserved-hold-key",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					keys := cls["keys"].([]any)
					cls["keys"] = append(keys, map[string]any{"name": "hold", "type": "enum", "values": []string{"true"}})
				}),
				wantPath: "store.classes[0].keys[2].name",
			},
			{
				name: "reserved-status-key",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					keys := cls["keys"].([]any)
					cls["keys"] = append(keys, map[string]any{"name": "status", "type": "id"})
				}),
				wantPath: "store.classes[0].keys[2].name",
			},
			{
				name: "bad-key-type",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					key := cls["keys"].([]any)[0].(map[string]any)
					key["type"] = "bool"
				}),
				wantPath: "store.classes[0].keys[0].type",
			},
			{
				name: "wrong-json-type-on-key-type",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					key := cls["keys"].([]any)[0].(map[string]any)
					key["type"] = 123
				}),
				wantPath: "store.classes[0].keys[0].type",
			},
			{
				name: "superseded-by-wrong-type",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					key := cls["keys"].([]any)[1].(map[string]any)
					key["type"] = "list"
				}),
				wantPath: "store.classes[0].keys[1].type",
			},
			{
				name: "superseded-without-superseded-by",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					cls["keys"] = cls["keys"].([]any)[:1]
				}),
				wantPath: "store.classes[0].keys",
			},
			{
				name: "enum-missing-values",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					delete(cls["keys"].([]any)[0].(map[string]any), "values")
				}),
				wantPath: "store.classes[0].keys[0].values",
			},
			{
				name: "enum-invalid-value",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					cls := doc["store"].(map[string]any)["classes"].([]any)[0].(map[string]any)
					cls["keys"].([]any)[0].(map[string]any)["values"] = []string{"-P0"}
				}),
				wantPath: "store.classes[0].keys[0].values[0]",
			},
			{
				name: "floor-undeclared-prefix",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["floors"] = map[string]any{"ZZ": 10}
				}),
				wantPath: "store.floors.ZZ",
			},
			{
				name: "floor-non-positive",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["floors"] = map[string]any{"BL": 0}
				}),
				wantPath: "store.floors.BL",
			},
			{
				name: "floor-non-integer",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["store"].(map[string]any)["floors"] = map[string]any{"BL": "81"}
				}),
				wantPath: "store.floors.BL",
			},
			{
				name: "id-prefix-collides-with-class0-prefix",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["id_prefix"] = "BL"
				}),
				wantPath: "project.id_prefix",
			},
			{
				name: "id-prefix-collides-with-class1-prefix",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["id_prefix"] = "VR"
				}),
				wantPath: "project.id_prefix",
			},
			{
				name: "id-prefix-invalid-format",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["id_prefix"] = "fee"
				}),
				wantPath: "project.id_prefix",
			},
			{
				name: "invalid-project-slug",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["project"].(map[string]any)["slug"] = "Bad Slug!"
				}),
				wantPath: "project.slug",
			},
			{
				name: "invalid-lease-ttl",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["lease"].(map[string]any)["ttl_seconds"] = 10
				}),
				wantPath: "lease.ttl_seconds",
			},
			{
				name: "invalid-lease-heartbeat",
				raw: mutateSchema2JSON(t, func(doc map[string]any) {
					doc["lease"].(map[string]any)["heartbeat_seconds"] = 1000
				}),
				wantPath: "lease.heartbeat_seconds",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := readConfig(writeTempConfig(t, tc.raw))
				if err == nil {
					t.Fatalf("expected E_CONFIG_INVALID naming %q, got nil", tc.wantPath)
				}
				if !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
					t.Errorf("error %q does not start with E_CONFIG_INVALID:", err.Error())
				}
				if !strings.Contains(err.Error(), tc.wantPath) {
					t.Errorf("error %q does not name JSON path %q", err.Error(), tc.wantPath)
				}
				if !IsSchema2ConfigError(err) {
					t.Errorf("IsSchema2ConfigError(%v) = false, want true", err)
				}
			})
		}
	})

	t.Run("schema2-syntax-and-trailing-json-still-tagged", func(t *testing.T) {
		for name, raw := range map[string]string{
			"truncated-after-schema2": `{"schema": 2, "project": {"slug": "demo"}, "store": {`,
			"multiple-json-values":    validSchema2ConfigJSON() + "\n{\"extra\": 1}\n",
		} {
			t.Run(name, func(t *testing.T) {
				_, err := readConfig(writeTempConfig(t, raw))
				if err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
					t.Fatalf("readConfig(%s) = %v, want E_CONFIG_INVALID", name, err)
				}
				if !IsSchema2ConfigError(err) {
					t.Fatalf("IsSchema2ConfigError(%v) = false, want true", err)
				}
			})
		}
	})

	t.Run("top-level-and-nested-case-mismatch-refused", func(t *testing.T) {
		// A5 acceptance case 1: capitalized "Schema": 1 with "store": null must be refused.
		schema1Upper := `{"Schema":1,"project":{"slug":"x","prefixes":["BL"]},"store":null}`
		if _, err := readConfig(writeTempConfig(t, schema1Upper)); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
			t.Fatalf("readConfig(Schema:1 with store:null) = %v, want E_CONFIG_INVALID", err)
		} else if IsSchema2ConfigError(err) {
			t.Fatalf("Schema:1 error must not satisfy IsSchema2ConfigError: %v", err)
		}

		// Schema 1 with capitalized "Store": null must also be refused.
		schema1UpperStore := `{"schema":1,"project":{"slug":"x","prefixes":["BL"]},"Store":null}`
		if _, err := readConfig(writeTempConfig(t, schema1UpperStore)); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
			t.Fatalf("readConfig(schema:1 with Store:null) = %v, want E_CONFIG_INVALID", err)
		} else if IsSchema2ConfigError(err) {
			t.Fatalf("schema:1 Store:null error must not satisfy IsSchema2ConfigError: %v", err)
		}

		// A5 acceptance case 2: capitalized "Schema": 2 with project.prefixes: [] must be refused
		// and tagged as schema-2 so `aira check --store` reports E_CONFIG_INVALID.
		schema2Upper := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["Schema"] = doc["schema"]
			delete(doc, "schema")
			doc["project"].(map[string]any)["prefixes"] = []string{}
		})
		if _, err := readConfig(writeTempConfig(t, schema2Upper)); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
			t.Fatalf("readConfig(Schema:2 with project.prefixes:[]) = %v, want E_CONFIG_INVALID", err)
		} else if !IsSchema2ConfigError(err) {
			t.Fatalf("Schema:2 error must satisfy IsSchema2ConfigError: %v", err)
		}

		// Nested case mismatch in schema 2 (project.Prefixes, top-level Store).
		schema2UpperPrefixes := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["project"].(map[string]any)["Prefixes"] = []string{}
		})
		if _, err := readConfig(writeTempConfig(t, schema2UpperPrefixes)); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") || !IsSchema2ConfigError(err) {
			t.Fatalf("readConfig(project.Prefixes) = %v, want schema-2 E_CONFIG_INVALID", err)
		}

		schema2UpperStore := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["Store"] = doc["store"]
			delete(doc, "store")
		})
		if _, err := readConfig(writeTempConfig(t, schema2UpperStore)); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") || !IsSchema2ConfigError(err) {
			t.Fatalf("readConfig(Store) = %v, want schema-2 E_CONFIG_INVALID", err)
		}
	})

	t.Run("IsSchema2ConfigError-false-for-non-schema2", func(t *testing.T) {
		if IsSchema2ConfigError(nil) {
			t.Fatal("IsSchema2ConfigError(nil) = true")
		}
		for name, raw := range map[string]string{
			"schema-3":       `{"schema":3,"project":{"slug":"demo"}}`,
			"schema-0":       `{"schema":0,"project":{"slug":"demo"}}`,
			"schema-1-error": `{"schema":1,"project":{"slug":"demo"}}`,
			"bad-json":       `not json`,
		} {
			_, err := readConfig(writeTempConfig(t, raw))
			if err == nil {
				t.Fatalf("%s: expected error", name)
			}
			if IsSchema2ConfigError(err) {
				t.Errorf("%s: IsSchema2ConfigError(%v) = true, want false", name, err)
			}
		}
	})

	t.Run("DiscoverConfig-works-with-HOME-and-XDG_STATE_HOME-unset", func(t *testing.T) {
		root := t.TempDir()
		gitInit(t, root)
		if err := os.MkdirAll(filepath.Join(root, ".aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".aira", "config"), []byte(validSchema2ConfigJSON()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", "")
		t.Setenv("XDG_STATE_HOME", "")

		proj, err := DiscoverConfig(context.Background(), root)
		if err != nil {
			t.Fatalf("DiscoverConfig with HOME & XDG_STATE_HOME unset failed: %v", err)
		}
		if proj.Config.Schema != 2 || proj.Config.Store == nil {
			t.Fatalf("DiscoverConfig returned unexpected config: %+v", proj.Config)
		}
		if proj.StateDir != "" {
			t.Fatalf("DiscoverConfig must not resolve StateDir, got %q", proj.StateDir)
		}
		if proj.Root == "" || proj.CommonDir == "" || proj.ProjectID == "" || proj.WorktreeID == "" {
			t.Fatalf("DiscoverConfig left git identity fields empty: %+v", proj)
		}

		// Discover still refuses when HOME & XDG_STATE_HOME are both unset.
		if _, err := Discover(context.Background(), root); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_MISSING:") {
			t.Fatalf("Discover with HOME & XDG_STATE_HOME unset = %v, want E_CONFIG_MISSING", err)
		}

		// DiscoverConfig on a broken schema-2 config preserves IsSchema2ConfigError.
		badRaw := mutateSchema2JSON(t, func(doc map[string]any) {
			doc["store"].(map[string]any)["dir"] = ".aira"
		})
		if err := os.WriteFile(filepath.Join(root, ".aira", "config"), []byte(badRaw+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = DiscoverConfig(context.Background(), root)
		if err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") || !IsSchema2ConfigError(err) {
			t.Fatalf("DiscoverConfig(bad schema 2) = %v, want E_CONFIG_INVALID with IsSchema2ConfigError=true", err)
		}
	})
}

func TestInitAdoptsSchema2Config(t *testing.T) {
	commitSchema2Repo := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		git := func(args ...string) {
			t.Helper()
			full := append([]string{"-C", root, "-c", "user.name=test", "-c", "user.email=test@invalid", "-c", "commit.gpgsign=false"}, args...)
			cmd := exec.Command("git", full...)
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		git("init", "-q")
		if err := os.MkdirAll(filepath.Join(root, ".aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "docs", "ledger"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".aira", "config"), []byte(validSchema2ConfigJSON()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "docs", "ledger", "BL-1.md"), []byte("---\nstatus: queued\n---\n**Seed item.**\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "-m", "seed schema 2")
		return root
	}

	t.Run("refuses-prefixes-flag-naming-store-classes", func(t *testing.T) {
		root := commitSchema2Repo(t)
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)

		for name, args := range map[string]map[string]any{
			"string":       {"prefixes": "BL"},
			"string-slice": {"prefixes": []string{"BL", "FEESPEND"}},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := Init(context.Background(), root, args)
				if err == nil {
					t.Fatal("Init with --prefixes on schema-2 config succeeded")
				}
				if !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
					t.Errorf("error %q does not start with E_CONFIG_INVALID:", err.Error())
				}
				if !strings.Contains(err.Error(), "store.classes") {
					t.Errorf("error %q does not name store.classes", err.Error())
				}
				if _, statErr := os.Stat(filepath.Join(root, ".aira", "tickets")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("refused init created .aira/tickets: %v", statErr)
				}
			})
		}
	})

	t.Run("adopts-committed-schema2-without-creating-tickets-dir", func(t *testing.T) {
		root := commitSchema2Repo(t)
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)

		res, err := Init(context.Background(), root, map[string]any{})
		if err != nil {
			t.Fatalf("Init adopting schema-2 config failed: %v", err)
		}
		if !res.Created || res.Project != "fastest-ee" || res.Config != ".aira/config" {
			t.Fatalf("unexpected InitResult: %+v", res)
		}
		if _, statErr := os.Stat(filepath.Join(root, ".aira", "tickets")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("schema-2 adoption created .aira/tickets: %v", statErr)
		}

		// Verify project and worktree were registered with no schema-1 prefixes claimed.
		proj, err := Discover(context.Background(), root)
		if err != nil {
			t.Fatalf("Discover after adoption: %v", err)
		}
		db, err := store.OpenDB(filepath.Join(proj.StateDir, "state.db"), filepath.Join(proj.StateDir, "registry.jsonl"))
		if err != nil {
			t.Fatalf("OpenDB: %v", err)
		}
		defer db.Close()
		reg, err := db.ProjectRegistration(context.Background(), proj.ProjectID)
		if err != nil {
			t.Fatalf("ProjectRegistration: %v", err)
		}
		if reg.Slug != "fastest-ee" || len(reg.Worktrees) == 0 {
			t.Fatalf("unexpected registration: %+v", reg)
		}
		if len(reg.Prefixes) != 0 {
			t.Fatalf("schema-2 adoption should register no schema-1 prefixes, got %+v", reg.Prefixes)
		}

		// Second init refuses as already adopted.
		if _, err := Init(context.Background(), root, map[string]any{}); err == nil || !strings.Contains(err.Error(), "E_ALREADY_INITIALIZED") {
			t.Fatalf("second init = %v, want E_ALREADY_INITIALIZED", err)
		}
	})

	t.Run("slug-and-id-prefix-mismatch-still-refused", func(t *testing.T) {
		root := commitSchema2Repo(t)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if _, err := PrepareInit(context.Background(), root, map[string]any{"project": "other"}); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
			t.Fatalf("slug mismatch = %v, want E_CONFIG_INVALID", err)
		}
		if _, err := PrepareInit(context.Background(), root, map[string]any{"id_prefix": "OTH"}); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
			t.Fatalf("id_prefix mismatch = %v, want E_CONFIG_INVALID", err)
		}
		if plan, err := PrepareInit(context.Background(), root, map[string]any{"project": "fastest-ee", "id_prefix": "FEE"}); err != nil || !plan.Adopt {
			t.Fatalf("matching project & id_prefix = (%+v, %v), want adopt=true", plan, err)
		}
	})
}

// verifies: AIRA-403
func TestSchema1ErrorWordingMatchesBase(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "unsupported-schema-3",
			raw:  `{"schema":3,"project":{"slug":"demo","prefixes":["BL"]}}`,
			want: "E_CONFIG_INVALID: unsupported config schema",
		},
		{
			name: "unsupported-schema-0",
			raw:  `{"schema":0,"project":{"slug":"demo","prefixes":["BL"]}}`,
			want: "E_CONFIG_INVALID: unsupported config schema",
		},
		{
			name: "lease-ttl-too-small",
			raw:  `{"schema":1,"project":{"slug":"demo","prefixes":["BL"]},"lease":{"ttl_seconds":10,"heartbeat_seconds":5}}`,
			want: "E_CONFIG_INVALID: lease ttl is outside the permitted range",
		},
		{
			name: "lease-ttl-too-large",
			raw:  `{"schema":1,"project":{"slug":"demo","prefixes":["BL"]},"lease":{"ttl_seconds":90000,"heartbeat_seconds":30}}`,
			want: "E_CONFIG_INVALID: lease ttl is outside the permitted range",
		},
		{
			name: "lease-heartbeat-negative",
			raw:  `{"schema":1,"project":{"slug":"demo","prefixes":["BL"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":-1}}`,
			want: "E_CONFIG_INVALID: heartbeat must be positive",
		},
		{
			name: "lease-heartbeat-gte-ttl",
			raw:  `{"schema":1,"project":{"slug":"demo","prefixes":["BL"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":900}}`,
			want: "E_CONFIG_INVALID: heartbeat must be shorter than ttl",
		},
		{
			name: "unknown-top-level-field",
			raw:  `{"schema":1,"project":{"slug":"proj","prefixes":["BL"]},"foo":1}`,
			want: `E_CONFIG_INVALID: json: unknown field "foo"`,
		},
		{
			name: "schema1-store-null",
			raw:  `{"schema":1,"project":{"slug":"proj","prefixes":["BL"]},"store":null}`,
			want: `E_CONFIG_INVALID: json: unknown field "store"`,
		},
		{
			name: "unknown-fields-reported-in-document-order",
			raw:  `{"schema":1,"project":{"slug":"proj","prefixes":["BL"]},"zz":1,"aa":2}`,
			want: `E_CONFIG_INVALID: json: unknown field "zz"`,
		},
		{
			name: "type-error-before-unknown-field-reported-first",
			raw:  `{"schema":1,"project":{"slug":123,"prefixes":["BL"]},"aa":1}`,
			want: `E_CONFIG_INVALID: json: cannot unmarshal number into Go struct field ProjectConfig.project.slug of type string`,
		},
		{
			name: "top-level-type-error-before-unknown-field-matches-config-struct-name",
			raw:  `{"schema":1,"lease":"bad","aa":1}`,
			want: `E_CONFIG_INVALID: json: cannot unmarshal string into Go struct field Config.lease of type app.LeaseConfig`,
		},
		{
			name: "top-level-array-names-config-like-v0.51",
			raw:  `[]`,
			want: `E_CONFIG_INVALID: json: cannot unmarshal array into Go value of type app.Config`,
		},
		{
			name: "top-level-number-names-config-like-v0.51",
			raw:  `1`,
			want: `E_CONFIG_INVALID: json: cannot unmarshal number into Go value of type app.Config`,
		},
		{
			name: "top-level-string-names-config-like-v0.51",
			raw:  `"x"`,
			want: `E_CONFIG_INVALID: json: cannot unmarshal string into Go value of type app.Config`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readConfig(writeTempConfig(t, tc.raw))
			if err == nil {
				t.Fatalf("expected error %q, got nil", tc.want)
			}
			if err.Error() != tc.want {
				t.Fatalf("got %q, want %q", err.Error(), tc.want)
			}
			if IsSchema2ConfigError(err) {
				t.Fatalf("schema-1 error must not satisfy IsSchema2ConfigError: %v", err)
			}
		})
	}
}

// verifies: AIRA-403
func TestDiscoverPreservesTrailingSpaceAndRefusesNewlinePath(t *testing.T) {
	ctx := context.Background()

	// O4: checkout directory ending in a space works cleanly.
	spaceDir := filepath.Join(t.TempDir(), "sp ")
	if err := os.MkdirAll(filepath.Join(spaceDir, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spaceDir, ".aira", "config"), []byte(validSchema2ConfigJSON()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit(t, spaceDir)

	root, err := discoverGitRoot(ctx, spaceDir, "not a git repo")
	if err != nil {
		t.Fatalf("discoverGitRoot(%q) failed: %v", spaceDir, err)
	}
	if root != spaceDir {
		t.Fatalf("discoverGitRoot(%q) = %q, want %q", spaceDir, root, spaceDir)
	}

	proj, err := DiscoverConfig(ctx, spaceDir)
	if err != nil {
		t.Fatalf("DiscoverConfig(%q) failed: %v", spaceDir, err)
	}
	if proj.Root != spaceDir {
		t.Fatalf("DiscoverConfig(%q).Root = %q, want %q", spaceDir, proj.Root, spaceDir)
	}
	if proj.CommonDir != filepath.Join(spaceDir, ".git") {
		t.Fatalf("DiscoverConfig(%q).CommonDir = %q, want %q", spaceDir, proj.CommonDir, filepath.Join(spaceDir, ".git"))
	}
	if proj.Config.Schema != 2 || proj.Config.Store == nil {
		t.Fatalf("DiscoverConfig(%q) unexpected config: %+v", spaceDir, proj.Config)
	}

	// O4: checkout directory containing a newline is refused with E_NOT_PROJECT.
	nlDir := filepath.Join(t.TempDir(), "has\nlf")
	if err := os.MkdirAll(filepath.Join(nlDir, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nlDir, ".aira", "config"), []byte(validSchema2ConfigJSON()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit(t, nlDir)

	if _, err := discoverGitRoot(ctx, nlDir, "not a git repo"); err == nil || !strings.HasPrefix(err.Error(), "E_NOT_PROJECT:") {
		t.Fatalf("discoverGitRoot(%q) = %v, want E_NOT_PROJECT", nlDir, err)
	}
	if _, err := DiscoverConfig(ctx, nlDir); err == nil || !strings.HasPrefix(err.Error(), "E_NOT_PROJECT:") {
		t.Fatalf("DiscoverConfig(%q) = %v, want E_NOT_PROJECT", nlDir, err)
	}
	if _, err := gitIdentity(ctx, nlDir); err == nil || !strings.HasPrefix(err.Error(), "E_NOT_PROJECT:") {
		t.Fatalf("gitIdentity(%q) = %v, want E_NOT_PROJECT", nlDir, err)
	}
}
