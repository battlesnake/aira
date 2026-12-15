package domain

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

// covers: AIRA-392, AIRA-403

// EntryFormatV1 is the normative format identifier for entry-v1 stores.
const EntryFormatV1 = "entry-v1"

// EntryStoreConfig is the pure schema-2 `store` configuration block.
// It holds no I/O or application state so internal/domain and internal/entry
// can validate and read stores without importing internal/app.
type EntryStoreConfig struct {
	Format  string             `json:"format"`
	Dir     string             `json:"dir"`
	Floors  map[string]int     `json:"floors,omitempty"`
	Classes []EntryClassConfig `json:"classes"`
}

// EntryClassConfig declares a named set of entry prefixes sharing one status
// vocabulary and one ordered front-matter key list.
type EntryClassConfig struct {
	Name          string           `json:"name"`
	Prefixes      []string         `json:"prefixes"`
	Statuses      []string         `json:"statuses"`
	Dead          []string         `json:"dead,omitempty"`
	DefaultStatus string           `json:"default_status,omitempty"`
	Keys          []EntryKeyConfig `json:"keys,omitempty"`
}

// EntryKeyConfig declares one optional front-matter key after `status`.
type EntryKeyConfig struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Values []string `json:"values,omitempty"`
}

// ClassForPrefix returns the class that declares prefix, if any.
func (c EntryStoreConfig) ClassForPrefix(prefix string) (EntryClassConfig, bool) {
	for _, cls := range c.Classes {
		if cls.HasPrefix(prefix) {
			return cls, true
		}
	}
	return EntryClassConfig{}, false
}

// AllPrefixes returns every declared prefix across all classes in config order.
func (c EntryStoreConfig) AllPrefixes() []string {
	var out []string
	for _, cls := range c.Classes {
		out = append(out, cls.Prefixes...)
	}
	return out
}

// HasPrefix reports whether prefix is declared by this class.
func (c EntryClassConfig) HasPrefix(prefix string) bool {
	for _, p := range c.Prefixes {
		if p == prefix {
			return true
		}
	}
	return false
}

// HasStatus reports whether status is in this class's vocabulary.
func (c EntryClassConfig) HasStatus(status string) bool {
	for _, s := range c.Statuses {
		if s == status {
			return true
		}
	}
	return false
}

// IsDeadStatus reports whether status is in this class's dead list.
func (c EntryClassConfig) IsDeadStatus(status string) bool {
	for _, d := range c.Dead {
		if d == status {
			return true
		}
	}
	return false
}

// KeyByName finds a declared key (other than `status`) by name and returns its
// config and 0-based index within Keys.
func (c EntryClassConfig) KeyByName(name string) (EntryKeyConfig, int, bool) {
	for i, k := range c.Keys {
		if k.Name == name {
			return k, i, true
		}
	}
	return EntryKeyConfig{}, -1, false
}

// ValidateEntryStoreConfig validates a schema-2 store config per section 3 of
// the entry-v1 specification. Every refusal returns an E_CONFIG_INVALID error
// naming the offending field's JSON path (e.g. store.classes[0].keys[0].type).
func ValidateEntryStoreConfig(cfg EntryStoreConfig) error {
	if cfg.Format != EntryFormatV1 {
		return fmt.Errorf("E_CONFIG_INVALID: store.format must be %q (got %q)", EntryFormatV1, cfg.Format)
	}
	if err := validateEntryStoreDir(cfg.Dir); err != nil {
		return err
	}
	if len(cfg.Classes) == 0 {
		return fmt.Errorf("E_CONFIG_INVALID: store.classes must contain at least one class")
	}

	seenClasses := make(map[string]bool, len(cfg.Classes))
	seenPrefixes := make(map[string]bool)

	for i, cls := range cfg.Classes {
		clsPath := fmt.Sprintf("store.classes[%d]", i)
		if !isValidEntryWord(cls.Name) {
			return fmt.Errorf("E_CONFIG_INVALID: %s.name %q must match ^[a-z][a-z0-9-]*$", clsPath, cls.Name)
		}
		if seenClasses[cls.Name] {
			return fmt.Errorf("E_CONFIG_INVALID: %s.name %q is duplicated", clsPath, cls.Name)
		}
		seenClasses[cls.Name] = true

		if len(cls.Prefixes) == 0 {
			return fmt.Errorf("E_CONFIG_INVALID: %s.prefixes must not be empty", clsPath)
		}
		for j, p := range cls.Prefixes {
			if !isValidEntryPrefix(p) {
				return fmt.Errorf("E_CONFIG_INVALID: %s.prefixes[%d] %q must match ^[A-Z]{2,}$", clsPath, j, p)
			}
			if seenPrefixes[p] {
				return fmt.Errorf("E_CONFIG_INVALID: %s.prefixes[%d] %q is already declared", clsPath, j, p)
			}
			seenPrefixes[p] = true
		}

		if len(cls.Statuses) == 0 {
			return fmt.Errorf("E_CONFIG_INVALID: %s.statuses must not be empty", clsPath)
		}
		seenStatuses := make(map[string]bool, len(cls.Statuses))
		for j, s := range cls.Statuses {
			if !isValidEntryWord(s) {
				return fmt.Errorf("E_CONFIG_INVALID: %s.statuses[%d] %q must match ^[a-z][a-z0-9-]*$", clsPath, j, s)
			}
			if seenStatuses[s] {
				return fmt.Errorf("E_CONFIG_INVALID: %s.statuses[%d] %q is duplicated", clsPath, j, s)
			}
			seenStatuses[s] = true
		}

		seenDead := make(map[string]bool, len(cls.Dead))
		for j, d := range cls.Dead {
			if !seenStatuses[d] {
				return fmt.Errorf("E_CONFIG_INVALID: %s.dead[%d] %q is not in statuses", clsPath, j, d)
			}
			if seenDead[d] {
				return fmt.Errorf("E_CONFIG_INVALID: %s.dead[%d] %q is duplicated", clsPath, j, d)
			}
			seenDead[d] = true
		}

		if cls.DefaultStatus != "" && !seenStatuses[cls.DefaultStatus] {
			return fmt.Errorf("E_CONFIG_INVALID: %s.default_status %q is not in statuses", clsPath, cls.DefaultStatus)
		}

		seenKeys := make(map[string]bool, len(cls.Keys))
		hasSupersededBy := false
		for j, key := range cls.Keys {
			keyPath := fmt.Sprintf("%s.keys[%d]", clsPath, j)
			if !isValidEntryKeyName(key.Name) {
				return fmt.Errorf("E_CONFIG_INVALID: %s.name %q must match ^[a-z][a-z0-9_]*$", keyPath, key.Name)
			}
			if key.Name == "status" {
				return fmt.Errorf("E_CONFIG_INVALID: %s.name must not be \"status\" (status is always first)", keyPath)
			}
			if key.Name == "blocked_by" || key.Name == "hold" {
				return fmt.Errorf("E_CONFIG_INVALID: %s.name %q is reserved and may not be declared in entry-v1", keyPath, key.Name)
			}
			if seenKeys[key.Name] {
				return fmt.Errorf("E_CONFIG_INVALID: %s.name %q is duplicated", keyPath, key.Name)
			}
			seenKeys[key.Name] = true

			switch key.Type {
			case "enum", "id", "list":
			default:
				return fmt.Errorf("E_CONFIG_INVALID: %s.type %q must be one of enum, id, list", keyPath, key.Type)
			}

			if key.Name == "superseded_by" {
				if key.Type != "id" {
					return fmt.Errorf("E_CONFIG_INVALID: %s.type for superseded_by must be \"id\" (got %q)", keyPath, key.Type)
				}
				hasSupersededBy = true
			}

			if key.Type == "enum" {
				if len(key.Values) == 0 {
					return fmt.Errorf("E_CONFIG_INVALID: %s.values must be non-empty for enum key", keyPath)
				}
				seenVals := make(map[string]bool, len(key.Values))
				for k, v := range key.Values {
					if err := ValidateEntryGeneralValue(v); err != nil {
						return fmt.Errorf("E_CONFIG_INVALID: %s.values[%d] %q: %v", keyPath, k, v, err)
					}
					if seenVals[v] {
						return fmt.Errorf("E_CONFIG_INVALID: %s.values[%d] %q is duplicated", keyPath, k, v)
					}
					seenVals[v] = true
				}
			} else if len(key.Values) > 0 {
				return fmt.Errorf("E_CONFIG_INVALID: %s.values is only allowed for enum keys", keyPath)
			}
		}

		if seenStatuses["superseded"] && !hasSupersededBy {
			return fmt.Errorf("E_CONFIG_INVALID: %s.keys must declare superseded_by (type id) when \"superseded\" is in statuses", clsPath)
		}
	}

	if len(cfg.Floors) > 0 {
		floorPrefixes := make([]string, 0, len(cfg.Floors))
		for p := range cfg.Floors {
			floorPrefixes = append(floorPrefixes, p)
		}
		sort.Strings(floorPrefixes)
		for _, p := range floorPrefixes {
			if !seenPrefixes[p] {
				return fmt.Errorf("E_CONFIG_INVALID: store.floors.%s names an undeclared prefix", p)
			}
			if cfg.Floors[p] <= 0 {
				return fmt.Errorf("E_CONFIG_INVALID: store.floors.%s must be a positive integer (got %d)", p, cfg.Floors[p])
			}
		}
	}

	return nil
}

func validateEntryStoreDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir must not be empty")
	}
	if !utf8.ValidString(dir) {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir must be valid UTF-8")
	}
	for _, r := range dir {
		if isControlChar(r) {
			return fmt.Errorf("E_CONFIG_INVALID: store.dir must not contain control characters")
		}
	}
	if strings.ContainsRune(dir, '\\') {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir %q must use forward slashes", dir)
	}
	if strings.HasPrefix(dir, "/") {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir %q must be relative", dir)
	}
	cleaned := path.Clean(dir)
	if cleaned != dir {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir %q must be a clean relative path", dir)
	}
	if dir == "." || dir == ".." || strings.HasPrefix(dir, "../") {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir %q must be a subdirectory inside the repository", dir)
	}
	for _, seg := range strings.Split(dir, "/") {
		if !isValidStoreDirSegment(seg) {
			return fmt.Errorf("E_CONFIG_INVALID: store.dir %q segment %q must match ^[A-Za-z0-9._-]+$", dir, seg)
		}
	}
	if dir == ".git" || strings.HasPrefix(dir, ".git/") {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir %q must not be under .git", dir)
	}
	if dir == ".aira" {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir must not be .aira itself (use a subdirectory such as .aira/ledger or docs/ledger)")
	}
	if dir == ".aira/tickets" || strings.HasPrefix(dir, ".aira/tickets/") ||
		dir == ".aira/requirements" || strings.HasPrefix(dir, ".aira/requirements/") {
		return fmt.Errorf("E_CONFIG_INVALID: store.dir %q must not be .aira/tickets or .aira/requirements", dir)
	}
	return nil
}

func isValidEntryWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
			return false
		}
	}
	return true
}

func isValidEntryPrefix(s string) bool {
	if len(s) < 2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

// isValidEntryKeyName reports whether s matches ^[a-z][a-z0-9_]*$.
// covers: AIRA-403
func isValidEntryKeyName(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_') {
			return false
		}
	}
	return true
}

func isValidStoreDirSegment(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}
