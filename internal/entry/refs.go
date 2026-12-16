package entry

import (
	"context"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"aira/internal/domain"
)

// covers: AIRA-399, AIRA-398, AIRA-396, AIRA-403

// RefsTotals carries the untruncated lengths of each paged array group in RefsData.
type RefsTotals struct {
	Entries        int `json:"entries"`
	SupersededFrom int `json:"superseded_from"`
}

// RefsData is the `data` payload of `aira refs` (entry-v1 contract, W5, A3-2).
type RefsData struct {
	Definition     *string    `json:"definition"`
	SupersededBy   *string    `json:"superseded_by"`
	SupersededFrom []string   `json:"superseded_from"`
	Entries        []string   `json:"entries"`
	Totals         RefsTotals `json:"totals"`
	Truncated      bool       `json:"truncated"`
}

// runRefs executes `aira refs <ID> [--limit N | --all]`.
func runRefs(ctx context.Context, project Project, args []string) Result {
	var rawIDs []string
	limit := DefaultRefsLimit
	seenLimit := false
	all := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, val, hasVal := splitOption(arg)
			switch name {
			case "--limit":
				if seenLimit {
					return selectorError("refs", "option --limit may occur once")
				}
				seenLimit = true
				if !hasVal {
					if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
						return selectorError("refs", "option --limit requires a positive integer")
					}
					i++
					val = args[i]
				}
				n, ok := parsePositiveInt(val)
				if !ok {
					if containsImpliedPrefixToken(val, project.IDPrefix) {
						return selectorError("refs", "option --limit requires a positive integer")
					}
					return selectorError("refs", fmt.Sprintf("option --limit requires a positive integer (got %q)", val))
				}
				limit = n
			case "--all":
				if hasVal {
					return selectorError("refs", "option --all takes no value")
				}
				if all {
					return selectorError("refs", "option --all may occur once")
				}
				all = true
			default:
				if containsImpliedPrefixToken(name, project.IDPrefix) {
					return selectorError("refs", "unknown option")
				}
				return selectorError("refs", fmt.Sprintf("unknown option %q", name))
			}
			continue
		}
		rawIDs = append(rawIDs, arg)
	}

	if seenLimit && all {
		return selectorError("refs", "--limit and --all are mutually exclusive")
	}
	if len(rawIDs) != 1 {
		return selectorError("refs", "refs requires exactly one entry ID")
	}

	id, ok := canonicalizeInputID(rawIDs[0], project.IDPrefix)
	if !ok {
		return invalidIDError("refs", rawIDs[0], project.IDPrefix)
	}

	files, failRes := readStoreFiles(ctx, project)
	if failRes != nil {
		return *failRes
	}
	validated := domain.ValidateEntryStore(project.Store, files)

	rawByName := make(map[string][]byte, len(files))
	for _, f := range files {
		if f.IsRegular {
			rawByName[f.Name] = f.Data
		}
	}

	var definition *string
	var supersededBy *string
	supersededFrom := make([]string, 0)
	entryMentions := make([]string, 0)

	for _, e := range validated.Entries {
		if e.ID == id {
			p := path.Join(project.Store.Dir, e.FileName)
			definition = &p
			if e.Stage12OK {
				if sb, ok := e.FieldValue("superseded_by"); ok {
					sbCopy := sb
					supersededBy = &sbCopy
				}
			}
			continue
		}

		if e.Stage12OK {
			if sb, ok := e.FieldValue("superseded_by"); ok && sb == id {
				supersededFrom = append(supersededFrom, e.ID)
			}
		}

		if raw, ok := rawByName[e.FileName]; ok && utf8.Valid(raw) {
			relPath := path.Join(project.Store.Dir, e.FileName)
			entryMentions = append(entryMentions, scanEntryMentions(relPath, string(raw), id)...)
		}
	}

	totals := RefsTotals{
		Entries:        len(entryMentions),
		SupersededFrom: len(supersededFrom),
	}

	var cutGroups []string
	if !all && len(entryMentions) > limit {
		omitted := len(entryMentions) - limit
		entryMentions = entryMentions[:limit]
		cutGroups = append(cutGroups, fmt.Sprintf("entries (%d omitted)", omitted))
	}
	if !all && len(supersededFrom) > limit {
		omitted := len(supersededFrom) - limit
		supersededFrom = supersededFrom[:limit]
		cutGroups = append(cutGroups, fmt.Sprintf("superseded_from (%d omitted)", omitted))
	}

	truncated := len(cutGroups) > 0
	var warnings []string
	if truncated {
		warnings = []string{fmt.Sprintf("%s: truncated %s; pass --all or a larger --limit to return all rows", CodeTruncated, strings.Join(cutGroups, ", "))}
	}

	return Result{
		OK:   true,
		Code: "OK",
		Data: RefsData{
			Definition:     definition,
			SupersededBy:   supersededBy,
			SupersededFrom: supersededFrom,
			Entries:        entryMentions,
			Totals:         totals,
			Truncated:      truncated,
		},
		Warnings: warnings,
		Exit:     0,
	}
}

func scanEntryMentions(relPath, text, id string) []string {
	trimmed := strings.TrimSuffix(text, "\n")
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	var hits []string
	for idx, line := range lines {
		if domain.ContainsIDMention(line, id) {
			hits = append(hits, fmt.Sprintf("%s:%d: %s", relPath, idx+1, line))
		}
	}
	return hits
}
