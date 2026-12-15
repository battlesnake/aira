package entry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"aira/internal/domain"
	"aira/internal/gitcontext"
)

// covers: AIRA-399, AIRA-398, AIRA-396, AIRA-403

// gitCallTimeout bounds every git subprocess launched by internal/entry so a
// hung git invocation cannot stall a read or hold entry-write.lock indefinitely
// (O5). Tests may shorten it.
var gitCallTimeout = 60 * time.Second

// RefsCommits summarizes commit-message references to an entry ID (W5).
type RefsCommits struct {
	Count  int      `json:"count"`
	Newest []string `json:"newest"`
}

// RefsTotals carries the untruncated lengths of each paged array group in RefsData.
type RefsTotals struct {
	Entries        int `json:"entries"`
	Files          int `json:"files"`
	SupersededFrom int `json:"superseded_from"`
}

// RefsData is the `data` payload of `aira refs` (entry-v1 contract, W5).
type RefsData struct {
	Definition     *string     `json:"definition"`
	SupersededBy   *string     `json:"superseded_by"`
	SupersededFrom []string    `json:"superseded_from"`
	Entries        []string    `json:"entries"`
	Files          []string    `json:"files"`
	Commits        RefsCommits `json:"commits"`
	Totals         RefsTotals  `json:"totals"`
	Truncated      bool        `json:"truncated"`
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

	fileMentions, err := gitGrepMentions(ctx, project, id)
	if err != nil {
		return errorResult("E_GIT_SCAN", fmt.Sprintf("E_GIT_SCAN: git grep failed: %v", err))
	}

	commits, err := gitLogMentions(ctx, project, id)
	if err != nil {
		return errorResult("E_GIT_SCAN", fmt.Sprintf("E_GIT_SCAN: git log failed: %v", err))
	}

	totals := RefsTotals{
		Entries:        len(entryMentions),
		Files:          len(fileMentions),
		SupersededFrom: len(supersededFrom),
	}

	var cutGroups []string
	if !all && len(entryMentions) > limit {
		omitted := len(entryMentions) - limit
		entryMentions = entryMentions[:limit]
		cutGroups = append(cutGroups, fmt.Sprintf("entries (%d omitted)", omitted))
	}
	if !all && len(fileMentions) > limit {
		omitted := len(fileMentions) - limit
		fileMentions = fileMentions[:limit]
		cutGroups = append(cutGroups, fmt.Sprintf("files (%d omitted)", omitted))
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
			Files:          fileMentions,
			Commits:        commits,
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

func runGit(ctx context.Context, root string, args ...string) (stdout, stderr string, exitCode int, err error) {
	timeout := gitCallTimeout
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{"-C", root}, args...)
	cmd := exec.CommandContext(callCtx, "git", fullArgs...)
	cmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 200 * time.Millisecond
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr == nil {
		return outBuf.String(), errBuf.String(), 0, nil
	}
	if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return outBuf.String(), errBuf.String(), -1, fmt.Errorf("git timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode(), runErr
	}
	return outBuf.String(), errBuf.String(), -1, runErr
}

func gitGrepMentions(ctx context.Context, project Project, id string) ([]string, error) {
	excludeSpec := ":(exclude)" + project.Store.Dir
	stdout, stderr, exitCode, err := runGit(ctx, project.Root, "grep", "--no-color", "-z", "-n", "--no-column", "--no-recurse-submodules", "-I", "-w", "-F", "-e", id, "--", ".", excludeSpec)
	if err != nil {
		if exitCode == 1 && strings.TrimSpace(stderr) == "" {
			return []string{}, nil
		}
		return nil, fmt.Errorf("%v (%s)", err, strings.TrimSpace(stderr))
	}
	return parseGitGrepNUL(stdout)
}

// parseGitGrepNUL parses NUL-framed `git grep --no-color -z -n --no-column`
// records (`path\x00line\x00text\n`) directly from raw output without splitting
// on LF before NUL, so tracked paths containing `\n` are preserved. Any
// malformed record returns an error instead of being silently skipped (R1).
// covers: AIRA-403
func parseGitGrepNUL(stdout string) ([]string, error) {
	if stdout == "" {
		return []string{}, nil
	}
	var hits []string
	rest := stdout
	for len(rest) > 0 {
		filePath, afterPath, ok1 := strings.Cut(rest, "\x00")
		if !ok1 || filePath == "" {
			return nil, fmt.Errorf("malformed git grep record: missing NUL after path")
		}
		lineNo, afterLine, ok2 := strings.Cut(afterPath, "\x00")
		if !ok2 || !isPositiveDigits(lineNo) {
			return nil, fmt.Errorf("malformed git grep record: invalid line number %q", lineNo)
		}
		nlIdx := strings.IndexByte(afterLine, '\n')
		if nlIdx < 0 {
			return nil, fmt.Errorf("malformed git grep record: missing trailing newline")
		}
		text := afterLine[:nlIdx]
		if strings.ContainsRune(text, '\x00') {
			return nil, fmt.Errorf("malformed git grep record: unexpected NUL in match text")
		}
		text = strings.TrimSuffix(text, "\r")
		hits = append(hits, fmt.Sprintf("%s:%s: %s", filePath, lineNo, text))
		rest = afterLine[nlIdx+1:]
	}
	return hits, nil
}

func isPositiveDigits(s string) bool {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')) {
			return false
		}
	}
	return true
}

func gitLogMentions(ctx context.Context, project Project, id string) (RefsCommits, error) {
	pattern := fmt.Sprintf(`(^|[^A-Za-z0-9_])%s([^A-Za-z0-9_]|$)`, id)
	stdout, stderr, exitCode, err := runGit(ctx, project.Root, "log", "-z", "--no-show-signature", "--no-color", "-E", "--grep", pattern, "--format=%H %s")
	if err != nil {
		if exitCode == 128 && strings.Contains(stderr, "does not have any commits yet") {
			return RefsCommits{Count: 0, Newest: []string{}}, nil
		}
		return RefsCommits{}, fmt.Errorf("%v (%s)", err, strings.TrimSpace(stderr))
	}
	return parseGitLogNUL(stdout)
}

// parseGitLogNUL parses NUL-terminated `git log -z --format=%H %s` records
// (R1).
// covers: AIRA-403
func parseGitLogNUL(stdout string) (RefsCommits, error) {
	if stdout == "" {
		return RefsCommits{Count: 0, Newest: []string{}}, nil
	}
	if !strings.HasSuffix(stdout, "\x00") {
		return RefsCommits{}, fmt.Errorf("malformed git log output: missing trailing NUL")
	}
	records := strings.Split(stdout[:len(stdout)-1], "\x00")
	newest := make([]string, 0, RefsCommitsNewestLimit)
	for _, rec := range records {
		sha, _, hasSpace := strings.Cut(rec, " ")
		if !hasSpace || (len(sha) != 40 && len(sha) != 64) || !isHexString(sha) {
			return RefsCommits{}, fmt.Errorf("malformed git log record")
		}
		if len(newest) < RefsCommitsNewestLimit {
			newest = append(newest, rec)
		}
	}
	return RefsCommits{
		Count:  len(records),
		Newest: newest,
	}, nil
}

func splitNonEmptyLines(s string) []string {
	s = strings.TrimRight(s, "\r\n")
	if s == "" {
		return nil
	}
	raw := strings.Split(s, "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		line = strings.TrimSuffix(line, "\r")
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
