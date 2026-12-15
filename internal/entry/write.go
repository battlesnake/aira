package entry

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"aira/internal/codes"
	"aira/internal/domain"
)

// covers: AIRA-401

const (
	// CodeEntryInvalid is returned (exit 1) when an edit targets an existing
	// file that fails stage 1 or 2 validation.
	CodeEntryInvalid = "E_ENTRY_INVALID"
	// CodeAllocationUnsafe is returned (exit 1) when create cannot safely
	// establish the prefix high-water mark (shallow repo, missing git objects,
	// or unreadable worktree/history state).
	CodeAllocationUnsafe = "E_ALLOCATION_UNSAFE"
	// CodeLockTimeout is returned (exit 1) when a write lock in
	// <git-common-dir>/aira/locks/ cannot be acquired within entryLockTimeout.
	CodeLockTimeout = "E_LOCK_TIMEOUT"
	// CodeIDExists is returned (exit 1) when link(2) finds the allocated entry
	// file already present in store.dir.
	CodeIDExists = "E_ID_EXISTS"
)

// entryLockTimeout is the maximum time any write verb waits on its exclusive
// flock in <git-common-dir>/aira/locks/ (section 4, W6). Tests may shorten it.
var entryLockTimeout = 30 * time.Second

// Package-private test hooks (nil in production) for deterministic concurrency
// and conflict tests without racy sleeps.
var (
	beforeCreateLink        func(targetPath string)
	beforeEditDigestRecheck func(targetPath string)
)

// EntryWriteData is the `data` payload returned on success by create, set, mv,
// and note (entry-v1 contract, W6).
type EntryWriteData struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// EntryProblemsData is the `data` payload returned when a write is refused
// because the existing file or candidate write has entry validation problems
// (section 2.12).
type EntryProblemsData struct {
	Problems []domain.EntryProblem `json:"problems"`
}

// acquireEntryLock acquires an exclusive non-blocking flock with bounded wait
// on <git-common-dir>/aira/locks/<lockName>. Lock files are never unlinked, so
// concurrent openers always synchronize on the same inode.
func acquireEntryLock(ctx context.Context, commonDir, lockName string) (func(), *Result) {
	if strings.TrimSpace(commonDir) == "" {
		res := errorResult("E_INTERNAL", "E_INTERNAL: git common directory is not set")
		return nil, &res
	}
	lockDir := filepath.Join(commonDir, "aira", "locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: create lock directory: %v", err))
		return nil, &res
	}
	lockPath := filepath.Join(lockDir, lockName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: open lock file %s: %v", lockName, err))
		return nil, &res
	}
	syscall.CloseOnExec(int(f.Fd()))

	timeout := entryLockTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = f.Close()
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				res := errorResult(CodeLockTimeout, fmt.Sprintf("%s: timed out waiting for lock %s", CodeLockTimeout, lockName))
				return nil, &res
			}
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: %v", ctxErr))
			return nil, &res
		}

		flockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if flockErr == nil {
			release := func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}
			return release, nil
		}
		if !errors.Is(flockErr, syscall.EWOULDBLOCK) && !errors.Is(flockErr, syscall.EAGAIN) && !errors.Is(flockErr, syscall.EINTR) {
			_ = f.Close()
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: flock %s: %v", lockName, flockErr))
			return nil, &res
		}

		select {
		case <-ctx.Done():
			_ = f.Close()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				res := errorResult(CodeLockTimeout, fmt.Sprintf("%s: timed out waiting for lock %s", CodeLockTimeout, lockName))
				return nil, &res
			}
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: %v", ctx.Err()))
			return nil, &res
		case <-timer.C:
			_ = f.Close()
			res := errorResult(CodeLockTimeout, fmt.Sprintf("%s: timed out after %s waiting for lock %s", CodeLockTimeout, timeout, lockName))
			return nil, &res
		case <-ticker.C:
		}
	}
}

func readerIsTerminal(r io.Reader) bool {
	if r == nil {
		return false
	}
	if known, ok := r.(interface{ IsTerminal() bool }); ok {
		return known.IsTerminal()
	}
	file, ok := r.(*os.File)
	if !ok {
		return false
	}
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		file.Fd(),
		uintptr(syscall.TCGETS),
		uintptr(unsafe.Pointer(&termios)),
	)
	return errno == 0
}

func readBodyFile(bodyFile string, stdin io.Reader, idPrefix string) (string, *Result) {
	if bodyFile == "-" {
		if stdin == nil {
			res := errorResult("E_ARGUMENT_INVALID", "E_ARGUMENT_INVALID: --body-file - requires non-interactive stdin")
			return "", &res
		}
		if readerIsTerminal(stdin) {
			res := errorResult("E_ARGUMENT_INVALID", "E_ARGUMENT_INVALID: --body-file - refuses a terminal on stdin; pipe input or pass a file path")
			return "", &res
		}
		raw, err := io.ReadAll(stdin)
		if err != nil {
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: reading stdin: %v", err))
			return "", &res
		}
		return string(raw), nil
	}
	raw, err := os.ReadFile(bodyFile)
	if err != nil {
		cleanPath := sanitizeImpliedPrefix(bodyFile, idPrefix)
		if errors.Is(err, os.ErrNotExist) {
			res := errorResult("E_NOT_FOUND", fmt.Sprintf("E_NOT_FOUND: body file %q does not exist", cleanPath))
			return "", &res
		}
		res := errorResult("E_ARGUMENT_INVALID", fmt.Sprintf("E_ARGUMENT_INVALID: cannot read body file %q: %v", cleanPath, sanitizeImpliedPrefix(err.Error(), idPrefix)))
		return "", &res
	}
	return string(raw), nil
}

func sanitizeProblems(problems []domain.EntryProblem, idPrefix string) []domain.EntryProblem {
	out := make([]domain.EntryProblem, len(problems))
	for i, p := range problems {
		p.Message = sanitizeImpliedPrefix(p.Message, idPrefix)
		out[i] = p
	}
	return out
}

func problemsErrorResult(code string, problems []domain.EntryProblem, idPrefix string) Result {
	clean := sanitizeProblems(problems, idPrefix)
	if code == "" && len(clean) > 0 {
		code = clean[0].Code
	}
	msg := code
	if len(clean) > 0 && clean[0].Message != "" {
		msg = fmt.Sprintf("%s: %s", code, clean[0].Message)
	}
	return Result{
		OK:    false,
		Code:  code,
		Data:  EntryProblemsData{Problems: clean},
		Error: msg,
		Exit:  codes.ExitForCode(code),
	}
}

func isValidKeyName(s string) bool {
	if len(s) == 0 || s[0] < 'a' || s[0] > 'z' {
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

func validateCreateFieldValueText(val string) (code, msg string) {
	if !utf8.ValidString(val) {
		return domain.CodeEntryText, "value is not valid UTF-8"
	}
	for _, r := range val {
		switch r {
		case 0x0000:
			return domain.CodeEntryText, "value must not contain NUL (U+0000)"
		case '\r':
			return domain.CodeEntryText, "value must not contain carriage return (U+000D)"
		case 0x0085:
			return domain.CodeEntryText, "value must not contain NEL (U+0085)"
		case 0x2028:
			return domain.CodeEntryText, "value must not contain LINE SEPARATOR (U+2028)"
		case 0x2029:
			return domain.CodeEntryText, "value must not contain PARAGRAPH SEPARATOR (U+2029)"
		case '\n':
			return domain.CodeEntryValue, "value must not contain newline"
		}
	}
	return "", ""
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// runCreate executes `aira create <PREFIX> [key=value ...] --body-file <path|->`.
func runCreate(ctx context.Context, project Project, args []string, stdin io.Reader) Result {
	var positionals []string
	var bodyFile string
	seenBodyFile := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, val, hasVal := splitOption(arg)
			if name != "--body-file" {
				return selectorError("create", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(name, project.IDPrefix)))
			}
			if seenBodyFile {
				return selectorError("create", "option --body-file may occur once")
			}
			seenBodyFile = true
			if !hasVal {
				if i+1 >= len(args) || (strings.HasPrefix(args[i+1], "-") && args[i+1] != "-") {
					return selectorError("create", "option --body-file requires a path or -")
				}
				i++
				val = args[i]
			}
			if val == "" {
				return selectorError("create", "option --body-file requires a path or -")
			}
			bodyFile = val
			continue
		}
		positionals = append(positionals, arg)
	}

	if len(positionals) == 0 {
		return selectorError("create", "create requires a prefix")
	}
	if !seenBodyFile {
		return selectorError("create", "create requires --body-file <path|->")
	}

	rawPrefix := strings.TrimSpace(positionals[0])
	cls, ok := project.Store.ClassForPrefix(rawPrefix)
	if !ok {
		cleanPrefix := sanitizeImpliedPrefix(rawPrefix, project.IDPrefix)
		return errorResult(domain.CodeEntryPrefix, fmt.Sprintf("%s: prefix %q is not declared in any class", domain.CodeEntryPrefix, cleanPrefix))
	}
	prefix := rawPrefix

	// Parse key=value arguments before reading stdin or acquiring any lock.
	fields := make(map[string]string, len(positionals))
	for _, arg := range positionals[1:] {
		key, val, hasEq := strings.Cut(arg, "=")
		if !hasEq || key == "" || strings.HasSuffix(key, "+") || strings.HasSuffix(key, "-") {
			return selectorError("create", fmt.Sprintf("malformed field argument %q (expected key=value)", sanitizeImpliedPrefix(arg, project.IDPrefix)))
		}
		if !isValidKeyName(key) || val == "" {
			prob := domain.EntryProblem{
				Path:    project.Store.Dir,
				ID:      nil,
				Code:    domain.CodeEntryLine,
				Message: fmt.Sprintf("invalid field %q=%q: key must match ^[a-z][a-z0-9_]*$ and value must be non-empty", key, val),
			}
			return problemsErrorResult(domain.CodeEntryLine, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		if key != "status" {
			if _, _, allowed := cls.KeyByName(key); !allowed {
				prob := domain.EntryProblem{
					Path:    project.Store.Dir,
					ID:      nil,
					Code:    domain.CodeEntryKey,
					Message: fmt.Sprintf("key %q is not allowed for class %q", key, cls.Name),
				}
				return problemsErrorResult(domain.CodeEntryKey, []domain.EntryProblem{prob}, project.IDPrefix)
			}
		}
		if _, dup := fields[key]; dup {
			prob := domain.EntryProblem{
				Path:    project.Store.Dir,
				ID:      nil,
				Code:    domain.CodeEntryKey,
				Message: fmt.Sprintf("duplicate key %q", key),
			}
			return problemsErrorResult(domain.CodeEntryKey, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		if errCode, errMsg := validateCreateFieldValueText(val); errCode != "" {
			prob := domain.EntryProblem{
				Path:    project.Store.Dir,
				ID:      nil,
				Code:    errCode,
				Message: fmt.Sprintf("key %q: %s", key, errMsg),
			}
			return problemsErrorResult(errCode, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		fields[key] = val
	}

	if _, hasStatus := fields["status"]; !hasStatus {
		if cls.DefaultStatus == "" {
			prob := domain.EntryProblem{
				Path:    project.Store.Dir,
				ID:      nil,
				Code:    domain.CodeEntryStatus,
				Message: fmt.Sprintf("missing required key \"status\" for class %q (no default_status configured); allowed statuses: %s", cls.Name, strings.Join(cls.Statuses, ", ")),
			}
			return problemsErrorResult(domain.CodeEntryStatus, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		fields["status"] = cls.DefaultStatus
	}

	// Read and normalise body text BEFORE acquiring entry-alloc.lock so a slow
	// stdin pipe never holds the repository-wide allocation lock.
	rawBody, failRes := readBodyFile(bodyFile, stdin, project.IDPrefix)
	if failRes != nil {
		return *failRes
	}
	body, normCode, normMsg := domain.NormalizeEntryUserText(rawBody)
	if normCode != "" {
		prob := domain.EntryProblem{
			Path:    project.Store.Dir,
			ID:      nil,
			Code:    normCode,
			Message: normMsg,
		}
		return problemsErrorResult(normCode, []domain.EntryProblem{prob}, project.IDPrefix)
	}

	// Pre-check stages 1-3 with a placeholder canonical filename so bad values
	// fail fast without taking the allocation lock.
	content := domain.RenderEntry(cls, fields, body)
	preCheck := domain.ParseEntry(project.Store, prefix+"-1.md", content)
	if len(preCheck.Problems) > 0 {
		return problemsErrorResult(preCheck.Problems[0].Code, preCheck.Problems, project.IDPrefix)
	}

	// Acquire exclusive repository-wide allocation lock.
	release, lockErr := acquireEntryLock(ctx, project.CommonDir, "entry-alloc.lock")
	if lockErr != nil {
		return *lockErr
	}
	defer release()

	// Step 1: refuse shallow repositories (fail closed).
	if failRes := checkNotShallowRepo(ctx, project.Root); failRes != nil {
		return *failRes
	}

	// Verify current worktree's store.dir exists.
	storeDir, failRes := ensureStoreDir(project)
	if failRes != nil {
		return *failRes
	}

	// Step 2: compute prefix high-water mark across (a) all worktrees,
	// (b) full git history across all refs and worktree HEADs, and (c) floor.
	highWater, failRes := computePrefixHighWater(ctx, project, storeDir, prefix)
	if failRes != nil {
		return *failRes
	}
	if highWater == math.MaxInt64 {
		return errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: prefix %s high-water mark overflows int64", CodeAllocationUnsafe, prefix))
	}

	nextNum := highWater + 1
	id := fmt.Sprintf("%s-%d", prefix, nextNum)
	fileName := id + ".md"
	relPath := path.Join(project.Store.Dir, fileName)
	targetPath := filepath.Join(storeDir, fileName)

	// Re-parse with the real allocated ID and evaluate stage 4 against the live
	// store before writing anything.
	parsed := domain.ParseEntry(project.Store, fileName, content)
	if len(parsed.Problems) > 0 {
		return problemsErrorResult(parsed.Problems[0].Code, parsed.Problems, project.IDPrefix)
	}
	if targetID, hasTarget := parsed.FieldValue("superseded_by"); hasTarget {
		if prob, failed := checkStage4Target(project, storeDir, parsed, targetID); failed {
			return problemsErrorResult(prob.Code, []domain.EntryProblem{prob}, project.IDPrefix)
		}
	}

	// Step 3: write to a dot-temp file in store.dir, fsync, link(2) to target,
	// then unlink temp file and best-effort sync store.dir.
	tmpFile, err := os.CreateTemp(storeDir, ".aira-entry-*.tmp")
	if err != nil {
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: create temp entry file: %v", err))
	}
	tmpName := tmpFile.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: chmod temp entry file: %v", err))
	}
	if _, err := tmpFile.Write(content); err != nil {
		_ = tmpFile.Close()
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: write temp entry file: %v", err))
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: fsync temp entry file: %v", err))
	}
	if err := tmpFile.Close(); err != nil {
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: close temp entry file: %v", err))
	}

	if beforeCreateLink != nil {
		beforeCreateLink(targetPath)
	}

	if err := os.Link(tmpName, targetPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errorResult(CodeIDExists, fmt.Sprintf("%s: entry file %s already exists", CodeIDExists, relPath))
		}
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: link %s: %v", relPath, err))
	}
	_ = os.Remove(tmpName)
	syncDir(storeDir)

	// Step 4: return allocated ID and path ONLY after link(2) has succeeded.
	return Result{
		OK:   true,
		Code: "OK",
		Data: EntryWriteData{
			ID:   id,
			Path: relPath,
		},
		Exit: 0,
	}
}

func checkNotShallowRepo(ctx context.Context, root string) *Result {
	stdout, stderr, _, err := runGit(ctx, root, "rev-parse", "--is-shallow-repository")
	if err != nil {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: cannot verify repository depth: %v (%s)", CodeAllocationUnsafe, err, strings.TrimSpace(stderr)))
		return &res
	}
	val := strings.TrimSpace(stdout)
	if val == "true" {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: cannot allocate entry ID in a shallow repository; unshallow the clone first", CodeAllocationUnsafe))
		return &res
	}
	if val != "false" {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: unexpected rev-parse --is-shallow-repository output %q", CodeAllocationUnsafe, val))
		return &res
	}
	return nil
}

func computePrefixHighWater(ctx context.Context, project Project, currentStoreDir, prefix string) (int64, *Result) {
	var highWater int64

	// (a) Scan store.dir in every worktree listed by `git worktree list --porcelain -z`.
	wtHigh, failRes := scanWorktreesHighWater(ctx, project, currentStoreDir, prefix)
	if failRes != nil {
		return 0, failRes
	}
	if wtHigh > highWater {
		highWater = wtHigh
	}

	// (b) Scan full git history across all refs and all worktree HEADs.
	histHigh, failRes := scanHistoryHighWater(ctx, project, prefix)
	if failRes != nil {
		return 0, failRes
	}
	if histHigh > highWater {
		highWater = histHigh
	}

	// (c) Configured floor in current worktree's .aira/config.
	if floor, ok := project.Store.Floors[prefix]; ok && int64(floor) > highWater {
		highWater = int64(floor)
	}

	return highWater, nil
}

func listWorktreePaths(ctx context.Context, root string) ([]string, error) {
	stdout, stderr, _, err := runGit(ctx, root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, fmt.Errorf("git worktree list failed: %v (%s)", err, strings.TrimSpace(stderr))
	}
	return parseWorktreePorcelainZ(stdout), nil
}

// parseWorktreePorcelainZ parses NUL-delimited `git worktree list --porcelain -z`
// output, skipping bare and prunable worktrees.
func parseWorktreePorcelainZ(raw string) []string {
	tokens := strings.Split(raw, "\x00")
	var paths []string
	var curPath string
	var curBare, curPrunable bool

	flush := func() {
		if curPath != "" && !curBare && !curPrunable {
			paths = append(paths, curPath)
		}
		curPath = ""
		curBare = false
		curPrunable = false
	}

	for _, tok := range tokens {
		if tok == "" {
			flush()
			continue
		}
		if strings.HasPrefix(tok, "worktree ") {
			curPath = strings.TrimPrefix(tok, "worktree ")
		} else if tok == "bare" {
			curBare = true
		} else if tok == "prunable" || strings.HasPrefix(tok, "prunable ") {
			curPrunable = true
		}
	}
	flush()
	return paths
}

func scanWorktreesHighWater(ctx context.Context, project Project, currentStoreDir, prefix string) (int64, *Result) {
	wtRoots, err := listWorktreePaths(ctx, project.Root)
	if err != nil {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: %v", CodeAllocationUnsafe, err))
		return 0, &res
	}

	relStore := filepath.FromSlash(project.Store.Dir)
	seen := make(map[string]bool, len(wtRoots)+1)
	dirs := make([]string, 0, len(wtRoots)+1)
	addDir := func(d string) {
		clean := filepath.Clean(d)
		if !seen[clean] {
			seen[clean] = true
			dirs = append(dirs, clean)
		}
	}
	addDir(currentStoreDir)
	for _, wt := range wtRoots {
		addDir(filepath.Join(wt, relStore))
	}

	scanOne := func(dir string) (int64, error) {
		f, openErr := os.Open(dir)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) || errors.Is(openErr, syscall.ENOTDIR) {
				return 0, nil
			}
			return 0, fmt.Errorf("cannot open worktree store %s: %v", dir, openErr)
		}
		names, readErr := f.Readdirnames(-1)
		_ = f.Close()
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, syscall.ENOTDIR) {
				return 0, nil
			}
			return 0, fmt.Errorf("cannot list worktree store %s: %v", dir, readErr)
		}
		var maxNum int64
		for _, name := range names {
			num, ok, parseErr := entryNumberForPrefix(name, prefix)
			if parseErr != nil {
				return 0, parseErr
			}
			if ok && num > maxNum {
				maxNum = num
			}
		}
		return maxNum, nil
	}

	if len(dirs) <= 4 {
		var maxNum int64
		for _, d := range dirs {
			if ctx.Err() != nil {
				res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: %v", CodeAllocationUnsafe, ctx.Err()))
				return 0, &res
			}
			n, scanErr := scanOne(d)
			if scanErr != nil {
				res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: %v", CodeAllocationUnsafe, scanErr))
				return 0, &res
			}
			if n > maxNum {
				maxNum = n
			}
		}
		return maxNum, nil
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > 8 {
		workers = 8
	}
	if workers > len(dirs) {
		workers = len(dirs)
	}

	jobs := make(chan string, len(dirs))
	for _, d := range dirs {
		jobs <- d
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		maxNum   int64
		firstErr error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var localMax int64
			for d := range jobs {
				if ctx.Err() != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = ctx.Err()
					}
					mu.Unlock()
					return
				}
				n, scanErr := scanOne(d)
				if scanErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = scanErr
					}
					mu.Unlock()
					return
				}
				if n > localMax {
					localMax = n
				}
			}
			mu.Lock()
			if localMax > maxNum {
				maxNum = localMax
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if firstErr != nil {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: %v", CodeAllocationUnsafe, firstErr))
		return 0, &res
	}
	return maxNum, nil
}

func scanHistoryHighWater(ctx context.Context, project Project, prefix string) (int64, *Result) {
	stdout, stderr, _, err := runGit(
		ctx,
		project.Root,
		"-c", "core.quotePath=false",
		"log",
		"--all",
		"--full-history",
		"-m",
		"--no-renames",
		"--diff-filter=A",
		"--name-only",
		"--format=",
		"--",
		project.Store.Dir,
	)
	if err != nil {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: git history scan failed: %v (%s)", CodeAllocationUnsafe, err, strings.TrimSpace(stderr)))
		return 0, &res
	}

	dirPrefix := project.Store.Dir + "/"
	var maxNum int64
	rest := stdout
	for len(rest) > 0 {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, dirPrefix) {
			continue
		}
		base := line[len(dirPrefix):]
		if strings.ContainsRune(base, '/') {
			continue
		}
		num, ok, parseErr := entryNumberForPrefix(base, prefix)
		if parseErr != nil {
			res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: %v", CodeAllocationUnsafe, parseErr))
			return 0, &res
		}
		if ok && num > maxNum {
			maxNum = num
		}
	}
	return maxNum, nil
}

func entryNumberForPrefix(fileName, prefix string) (int64, bool, error) {
	id, ok := domain.EntryIDFromFileName(fileName)
	if !ok {
		return 0, false, nil
	}
	p, numStr, _, ok := domain.ParseEntryID(id)
	if !ok || p != prefix {
		return 0, false, nil
	}
	num, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("entry number %q in %q overflows int64", numStr, fileName)
	}
	return num, true, nil
}

// runSet executes `aira set <ID> <arg>... [--unset <key>]`.
func runSet(ctx context.Context, project Project, args []string) Result {
	var positionals []string
	var unsets []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, val, hasVal := splitOption(arg)
			if name != "--unset" {
				return selectorError("set", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(name, project.IDPrefix)))
			}
			if !hasVal {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return selectorError("set", "option --unset requires a key name")
				}
				i++
				val = args[i]
			}
			if val == "" {
				return selectorError("set", "option --unset requires a key name")
			}
			unsets = append(unsets, val)
			continue
		}
		positionals = append(positionals, arg)
	}

	if len(positionals) == 0 {
		return selectorError("set", "set requires an entry ID and at least one edit or --unset")
	}

	id, ok := canonicalizeInputID(positionals[0], project.IDPrefix)
	if !ok {
		return invalidIDError("set", positionals[0], project.IDPrefix)
	}

	editArgs := positionals[1:]
	if len(editArgs) == 0 && len(unsets) == 0 {
		return selectorError("set", "set requires at least one edit (key=value, key+=token, key-=token) or --unset <key>")
	}

	op := domain.EntryEditOp{Unset: unsets}
	for _, raw := range editArgs {
		lhs, rhs, hasEq := strings.Cut(raw, "=")
		if !hasEq || lhs == "" {
			return selectorError("set", fmt.Sprintf("malformed edit %q (expected key=value, key+=token, or key-=token)", sanitizeImpliedPrefix(raw, project.IDPrefix)))
		}
		switch {
		case strings.HasSuffix(lhs, "+"):
			key := lhs[:len(lhs)-1]
			if key == "" {
				return selectorError("set", fmt.Sprintf("malformed edit %q (missing key name)", sanitizeImpliedPrefix(raw, project.IDPrefix)))
			}
			op.Append = append(op.Append, [2]string{key, rhs})
		case strings.HasSuffix(lhs, "-"):
			key := lhs[:len(lhs)-1]
			if key == "" {
				return selectorError("set", fmt.Sprintf("malformed edit %q (missing key name)", sanitizeImpliedPrefix(raw, project.IDPrefix)))
			}
			op.Remove = append(op.Remove, [2]string{key, rhs})
		default:
			op.Set = append(op.Set, [2]string{lhs, rhs})
		}
	}

	return applyAtomicEntryEdit(ctx, project, id, op)
}

// runMv executes `aira mv <ID> <status>`, the exact equivalent of
// `aira set <ID> status=<status>`.
func runMv(ctx context.Context, project Project, args []string) Result {
	var positionals []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, _, _ := splitOption(arg)
			return selectorError("mv", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(name, project.IDPrefix)))
		}
		positionals = append(positionals, arg)
	}
	if len(positionals) != 2 {
		return selectorError("mv", "mv requires an entry ID and a status")
	}

	id, ok := canonicalizeInputID(positionals[0], project.IDPrefix)
	if !ok {
		return invalidIDError("mv", positionals[0], project.IDPrefix)
	}

	op := domain.EntryEditOp{
		Set: [][2]string{{"status", positionals[1]}},
	}
	return applyAtomicEntryEdit(ctx, project, id, op)
}

// runNote executes `aira note <ID> --body-file <path|->`.
func runNote(ctx context.Context, project Project, args []string, stdin io.Reader) Result {
	var positionals []string
	var bodyFile string
	seenBodyFile := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, val, hasVal := splitOption(arg)
			if name != "--body-file" {
				return selectorError("note", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(name, project.IDPrefix)))
			}
			if seenBodyFile {
				return selectorError("note", "option --body-file may occur once")
			}
			seenBodyFile = true
			if !hasVal {
				if i+1 >= len(args) || (strings.HasPrefix(args[i+1], "-") && args[i+1] != "-") {
					return selectorError("note", "option --body-file requires a path or -")
				}
				i++
				val = args[i]
			}
			if val == "" {
				return selectorError("note", "option --body-file requires a path or -")
			}
			bodyFile = val
			continue
		}
		positionals = append(positionals, arg)
	}

	if len(positionals) != 1 {
		return selectorError("note", "note requires exactly one entry ID")
	}
	if !seenBodyFile {
		return selectorError("note", "note requires --body-file <path|->")
	}

	id, ok := canonicalizeInputID(positionals[0], project.IDPrefix)
	if !ok {
		return invalidIDError("note", positionals[0], project.IDPrefix)
	}

	// Read note body BEFORE acquiring entry-<ID>.lock.
	rawNote, failRes := readBodyFile(bodyFile, stdin, project.IDPrefix)
	if failRes != nil {
		return *failRes
	}

	op := domain.EntryEditOp{Note: &rawNote}
	return applyAtomicEntryEdit(ctx, project, id, op)
}

// applyAtomicEntryEdit runs the shared edit write path under
// <git-common-dir>/aira/locks/entry-<ID>.lock:
//  1. read target file and record SHA-256 digest;
//  2. verify stages 1-2 (else E_ENTRY_INVALID, exit 1);
//  3. apply op and verify stages 1-3 and no new stage-4 problem across the store;
//  4. write dot-temp file in store.dir and fsync;
//  5. re-read original and compare SHA-256 digest (else E_WRITE_CONFLICT, exit 1);
//  6. rename temp file atomically over the original.
func applyAtomicEntryEdit(ctx context.Context, project Project, id string, op domain.EntryEditOp) Result {
	storeDir, failRes := ensureStoreDir(project)
	if failRes != nil {
		return *failRes
	}

	release, lockErr := acquireEntryLock(ctx, project.CommonDir, "entry-"+id+".lock")
	if lockErr != nil {
		return *lockErr
	}
	defer release()

	fileName := id + ".md"
	relPath := path.Join(project.Store.Dir, fileName)
	targetPath := filepath.Join(storeDir, fileName)

	info, err := os.Lstat(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errorResult("E_NOT_FOUND", fmt.Sprintf("E_NOT_FOUND: entry %s does not exist", id))
		}
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: stat %s: %v", relPath, err))
	}
	if !info.Mode().IsRegular() {
		prob := domain.EntryProblem{
			Path:    relPath,
			ID:      &id,
			Code:    domain.CodeEntryName,
			Message: fmt.Sprintf("%q is not a regular file", fileName),
		}
		return problemsErrorResult(CodeEntryInvalid, []domain.EntryProblem{prob}, project.IDPrefix)
	}

	beforeBytes, err := os.ReadFile(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errorResult("E_NOT_FOUND", fmt.Sprintf("E_NOT_FOUND: entry %s does not exist", id))
		}
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: read %s: %v", relPath, err))
	}
	beforeHash := sha256.Sum256(beforeBytes)

	editRes := domain.ApplyEntryEdit(project.Store, fileName, beforeBytes, op)
	if editRes.BeforeInvalid {
		clean := sanitizeProblems(editRes.Problems, project.IDPrefix)
		detail := "failed stage 1-2 validation"
		if len(clean) > 0 && clean[0].Message != "" {
			detail = clean[0].Message
		}
		return Result{
			OK:    false,
			Code:  CodeEntryInvalid,
			Data:  EntryProblemsData{Problems: clean},
			Error: fmt.Sprintf("%s: existing entry %s cannot be edited: %s", CodeEntryInvalid, id, detail),
			Exit:  codes.ExitForCode(CodeEntryInvalid),
		}
	}
	if editRes.ErrorCode != "" {
		return problemsErrorResult(editRes.ErrorCode, editRes.Problems, project.IDPrefix)
	}

	// Stage-4 check: ensure the edit introduces no new stage-4 problem anywhere
	// in the store (both outgoing from id and incoming to id if its status
	// transitioned into a dead status).
	newStage4, stage4Fail := findNewStage4Problems(ctx, project, storeDir, fileName, beforeBytes, editRes.After)
	if stage4Fail != nil {
		return *stage4Fail
	}
	if len(newStage4) > 0 {
		return problemsErrorResult(newStage4[0].Code, newStage4, project.IDPrefix)
	}

	// Write dot-temp file in store.dir and fsync.
	tmpFile, err := os.CreateTemp(storeDir, ".aira-entry-*.tmp")
	if err != nil {
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: create temp entry file: %v", err))
	}
	tmpName := tmpFile.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	if err := tmpFile.Chmod(mode); err != nil {
		_ = tmpFile.Close()
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: chmod temp entry file: %v", err))
	}
	if _, err := tmpFile.Write(editRes.After); err != nil {
		_ = tmpFile.Close()
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: write temp entry file: %v", err))
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: fsync temp entry file: %v", err))
	}
	if err := tmpFile.Close(); err != nil {
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: close temp entry file: %v", err))
	}

	if beforeEditDigestRecheck != nil {
		beforeEditDigestRecheck(targetPath)
	}

	// Re-read original and compare digest to catch a hand edit in between.
	recheckInfo, err := os.Lstat(targetPath)
	if err != nil || !recheckInfo.Mode().IsRegular() {
		return errorResult("E_WRITE_CONFLICT", fmt.Sprintf("E_WRITE_CONFLICT: %s changed concurrently before rename", relPath))
	}
	currentBytes, err := os.ReadFile(targetPath)
	if err != nil {
		return errorResult("E_WRITE_CONFLICT", fmt.Sprintf("E_WRITE_CONFLICT: %s changed concurrently before rename", relPath))
	}
	if sha256.Sum256(currentBytes) != beforeHash {
		return errorResult("E_WRITE_CONFLICT", fmt.Sprintf("E_WRITE_CONFLICT: %s was modified concurrently; re-read and retry", relPath))
	}

	if err := os.Rename(tmpName, targetPath); err != nil {
		return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: rename %s: %v", relPath, err))
	}
	renamed = true
	syncDir(storeDir)

	return Result{
		OK:   true,
		Code: "OK",
		Data: EntryWriteData{
			ID:   id,
			Path: relPath,
		},
		Exit: 0,
	}
}

// findNewStage4Problems returns any stage-4 superseded_by problems that exist
// after replacing fileName's bytes with afterBytes that did not already exist
// with beforeBytes (section 2.12).
func findNewStage4Problems(ctx context.Context, project Project, storeDir, fileName string, beforeBytes, afterBytes []byte) ([]domain.EntryProblem, *Result) {
	beforeEntry := domain.ParseEntry(project.Store, fileName, beforeBytes)
	afterEntry := domain.ParseEntry(project.Store, fileName, afterBytes)

	var newProblems []domain.EntryProblem

	// Direction 1: outgoing superseded_by from the edited entry itself.
	if targetAfter, hasAfter := afterEntry.FieldValue("superseded_by"); hasAfter {
		if probAfter, failedAfter := checkStage4Target(project, storeDir, afterEntry, targetAfter); failedAfter {
			alreadyExisted := false
			if len(beforeEntry.Problems) == 0 {
				if targetBefore, hasBefore := beforeEntry.FieldValue("superseded_by"); hasBefore && targetBefore == targetAfter {
					if probBefore, failedBefore := checkStage4Target(project, storeDir, beforeEntry, targetBefore); failedBefore &&
						probBefore.Code == probAfter.Code && probBefore.Message == probAfter.Message {
						alreadyExisted = true
					}
				}
			}
			if !alreadyExisted {
				newProblems = append(newProblems, probAfter)
			}
		}
	}

	// Direction 2: incoming superseded_by from other entries if this entry's
	// status transitioned into a dead status for its class.
	cls, hasCls := project.Store.ClassForPrefix(afterEntry.Prefix)
	afterStatus, _ := afterEntry.FieldValue("status")
	beforeStatus, hasBeforeStatus := beforeEntry.FieldValue("status")
	beforeWasDead := hasCls && beforeEntry.Stage12OK && hasBeforeStatus && cls.IsDeadStatus(beforeStatus)
	if hasCls && cls.IsDeadStatus(afterStatus) && !beforeWasDead {
		files, failRes := readStoreFiles(ctx, project)
		if failRes != nil {
			return nil, failRes
		}
		var incoming []domain.EntryProblem
		for _, f := range files {
			if !f.IsRegular || f.Name == fileName || !domain.IsValidEntryFileName(f.Name) {
				continue
			}
			other := domain.ParseEntry(project.Store, f.Name, f.Data)
			if len(other.Problems) > 0 {
				continue
			}
			if sb, ok := other.FieldValue("superseded_by"); ok && sb == afterEntry.ID {
				otherID := other.ID
				incoming = append(incoming, domain.EntryProblem{
					Path:    path.Join(project.Store.Dir, other.FileName),
					ID:      &otherID,
					Code:    domain.CodeEntrySuperseded,
					Message: fmt.Sprintf("superseded_by target %q has dead status %q", afterEntry.ID, afterStatus),
				})
			}
		}
		sort.Slice(incoming, func(i, j int) bool {
			return incoming[i].Path < incoming[j].Path
		})
		newProblems = append(newProblems, incoming...)
	}

	return newProblems, nil
}
