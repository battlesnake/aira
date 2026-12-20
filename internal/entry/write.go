package entry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"aira/internal/codes"
	"aira/internal/domain"
	"aira/internal/gitcontext"
)

// covers: AIRA-401, AIRA-403

const entryWriteLockName = "entry-write.lock"

const (
	// CodeEntryInvalid is returned (exit 1) when an edit targets an existing
	// file that fails stage 1 or 2 validation.
	CodeEntryInvalid = "E_ENTRY_INVALID"
	// CodeAllocationUnsafe is returned (exit 1) when create cannot safely
	// establish the prefix high-water mark (unreadable worktree state, corrupt
	// high-water file, or int64 overflow).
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

// gitCallTimeout bounds the git subprocess launched by internal/entry so a
// hung git invocation cannot hold entry-write.lock indefinitely (A3-3). It
// stays below entryLockTimeout so one hung git cannot time every waiting
// writer out (A4-3). Tests may shorten it.
var gitCallTimeout = 15 * time.Second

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

// lockTimeoutResult is the E_LOCK_TIMEOUT refusal. Developers delete a
// timed-out `*.lock` out of git habit; deleting entry-write.lock while a
// writer holds it lets two writers allocate the same ID (A4-3).
func lockTimeoutResult(timeout time.Duration) *Result {
	return lockRefusal(fmt.Sprintf("timed out after %s waiting for lock %s: another aira write holds it", timeout, entryWriteLockName))
}

// lockWaitEndedResult refuses a lock wait cut short by the command context.
// An expired deadline names no holder: an earlier step, such as a slow git
// call, can use up the deadline before the lock is ever contended.
func lockWaitEndedResult(ctxErr error) *Result {
	if !errors.Is(ctxErr, context.DeadlineExceeded) {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: %v", ctxErr))
		return &res
	}
	return lockRefusal(fmt.Sprintf("the command deadline expired before lock %s was acquired; it may have been spent before the wait began", entryWriteLockName))
}

func lockRefusal(cause string) *Result {
	res := errorResult(CodeLockTimeout, fmt.Sprintf(
		"%s: %s; the lock is an flock released when its holder exits, so it is never stale; do not delete the lock file, retry instead",
		CodeLockTimeout, cause))
	return &res
}

// acquireEntryLock acquires an exclusive non-blocking flock with bounded wait
// on <git-common-dir>/aira/locks/entry-write.lock, opened O_RDWR|O_CREATE so
// exclusive flock works on NFS as well as local filesystems (R6, O1).
// covers: AIRA-401, AIRA-403
func acquireEntryLock(ctx context.Context, commonDir string) (func(), *Result) {
	if strings.TrimSpace(commonDir) == "" {
		res := errorResult("E_INTERNAL", "E_INTERNAL: git common directory is not set")
		return nil, &res
	}
	lockDir := filepath.Join(commonDir, "aira", "locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: create lock directory: %v", err))
		return nil, &res
	}
	lockPath := filepath.Join(lockDir, entryWriteLockName)

	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: open lock file %s: %v", entryWriteLockName, err))
		return nil, &res
	}
	syscall.CloseOnExec(int(f.Fd()))

	timeout := entryLockTimeout
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = f.Close()
			return nil, lockWaitEndedResult(ctxErr)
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
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: flock %s: %v", entryWriteLockName, flockErr))
			return nil, &res
		}

		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, lockWaitEndedResult(ctx.Err())
		case <-timer.C:
			_ = f.Close()
			return nil, lockTimeoutResult(timeout)
		case <-ticker.C:
		}
	}
}

// sweepStaleEntryTempFiles removes leftover `.aira-entry-*.tmp` temp files in
// storeDir left behind by a hard-killed prior writer (R4). Callers must hold
// entry-write.lock; other dot-files (such as .keep) and directories are left
// untouched.
// covers: AIRA-403
func sweepStaleEntryTempFiles(storeDir string) {
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		return
	}
	for _, de := range entries {
		name := de.Name()
		if !isEntryTempFileName(name) || de.IsDir() {
			continue
		}
		_ = os.Remove(filepath.Join(storeDir, name))
	}
}

func isEntryTempFileName(name string) bool {
	return strings.HasPrefix(name, ".aira-entry-") && strings.HasSuffix(name, ".tmp")
}

func readerIsTerminal(r io.Reader) bool {
	if r == nil {
		return false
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
		if errors.Is(err, os.ErrNotExist) {
			if containsImpliedPrefixToken(bodyFile, idPrefix) {
				res := errorResult("E_NOT_FOUND", "E_NOT_FOUND: --body-file path does not exist")
				return "", &res
			}
			res := errorResult("E_NOT_FOUND", fmt.Sprintf("E_NOT_FOUND: body file %q does not exist", bodyFile))
			return "", &res
		}
		if containsImpliedPrefixToken(bodyFile, idPrefix) || containsImpliedPrefixToken(err.Error(), idPrefix) {
			res := errorResult("E_ARGUMENT_INVALID", "E_ARGUMENT_INVALID: cannot read --body-file")
			return "", &res
		}
		res := errorResult("E_ARGUMENT_INVALID", fmt.Sprintf("E_ARGUMENT_INVALID: cannot read body file %q: %v", bodyFile, err))
		return "", &res
	}
	return string(raw), nil
}

func problemsErrorResult(code string, problems []domain.EntryProblem, idPrefix string) Result {
	clean := redactImpliedPrefixProblems(problems, idPrefix)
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

// createProblemsResult normalises every problem in a refused create so it names
// store.dir with id=nil and never leaks a placeholder or unrelated entry path (A7).
func createProblemsResult(storeDir, code string, problems []domain.EntryProblem, idPrefix string) Result {
	normalized := make([]domain.EntryProblem, len(problems))
	for i, p := range problems {
		p.Path = storeDir
		p.ID = nil
		normalized[i] = p
	}
	return problemsErrorResult(code, normalized, idPrefix)
}

func syncDirErr(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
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
				if containsImpliedPrefixToken(name, project.IDPrefix) {
					return selectorError("create", "unknown option")
				}
				return selectorError("create", fmt.Sprintf("unknown option %q", name))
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
	prefix, canonOK := canonicalizeInputPrefix(rawPrefix, project.IDPrefix)
	cls, ok := project.Store.ClassForPrefix(prefix)
	if !canonOK || !ok {
		if containsImpliedPrefixToken(rawPrefix, project.IDPrefix) {
			return errorResult(domain.CodeEntryPrefix, fmt.Sprintf("%s: prefix argument is not declared in any class", domain.CodeEntryPrefix))
		}
		return errorResult(domain.CodeEntryPrefix, fmt.Sprintf("%s: prefix %q is not declared in any class", domain.CodeEntryPrefix, rawPrefix))
	}

	// Parse key=value arguments before reading stdin or acquiring any lock.
	seenKeys := make(map[string]bool, len(positionals))
	setPairs := make([][2]string, 0, len(positionals))
	for _, arg := range positionals[1:] {
		key, val, hasEq := strings.Cut(arg, "=")
		if !hasEq || key == "" || strings.HasSuffix(key, "+") || strings.HasSuffix(key, "-") {
			if containsImpliedPrefixToken(arg, project.IDPrefix) {
				return selectorError("create", "malformed field argument (expected key=value)")
			}
			return selectorError("create", fmt.Sprintf("malformed field argument %q (expected key=value)", arg))
		}
		if seenKeys[key] {
			prob := domain.EntryProblem{
				Path:    project.Store.Dir,
				ID:      nil,
				Code:    domain.CodeEntryKey,
				Message: fmt.Sprintf("duplicate key %q", key),
			}
			return createProblemsResult(project.Store.Dir, domain.CodeEntryKey, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		seenKeys[key] = true
		if keyCfg, _, allowed := cls.KeyByName(key); allowed && keyCfg.Type == "id" {
			if canon, ok := canonicalizeInputID(val, project.IDPrefix); ok {
				val = canon
			}
		}
		setPairs = append(setPairs, [2]string{key, val})
	}

	if !seenKeys["status"] {
		if cls.DefaultStatus == "" {
			prob := domain.EntryProblem{
				Path:    project.Store.Dir,
				ID:      nil,
				Code:    domain.CodeEntryStatus,
				Message: fmt.Sprintf("missing required key \"status\" for class %q (no default_status configured); allowed statuses: %s", cls.Name, strings.Join(cls.Statuses, ", ")),
			}
			return createProblemsResult(project.Store.Dir, domain.CodeEntryStatus, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		setPairs = append(setPairs, [2]string{"status", cls.DefaultStatus})
	}

	// Pre-validate fields through domain.ApplyEntryEdit BEFORE reading stdin
	// or acquiring entry-write.lock so bad keys/values fail fast without
	// duplicating key-syntax or text-validation rules.
	seedStatus := "queued"
	if len(cls.Statuses) > 0 {
		seedStatus = cls.Statuses[0]
	}
	preCheck := domain.ApplyEntryEdit(
		project.Store,
		prefix+"-1.md",
		[]byte("---\nstatus: "+seedStatus+"\n---\nX.\n"),
		domain.EntryEditOp{Set: setPairs},
	)
	if preCheck.ErrorCode != "" {
		return createProblemsResult(project.Store.Dir, preCheck.ErrorCode, preCheck.Problems, project.IDPrefix)
	}

	// Read and normalise body text BEFORE acquiring entry-write.lock so a slow
	// stdin pipe never holds the store-wide write lock.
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
		return createProblemsResult(project.Store.Dir, normCode, []domain.EntryProblem{prob}, project.IDPrefix)
	}

	// Render canonical bytes and verify stages 1-3 with the real body.
	rendered := domain.ApplyEntryEdit(
		project.Store,
		prefix+"-1.md",
		[]byte("---\nstatus: "+seedStatus+"\n---\n"+body+"\n"),
		domain.EntryEditOp{Set: setPairs},
	)
	if rendered.ErrorCode != "" {
		return createProblemsResult(project.Store.Dir, rendered.ErrorCode, rendered.Problems, project.IDPrefix)
	}
	content := rendered.After

	// Acquire the single store-wide exclusive write lock (A1).
	release, lockErr := acquireEntryLock(ctx, project.CommonDir)
	if lockErr != nil {
		return *lockErr
	}
	defer release()

	// Verify current worktree's store.dir exists and has no symlink component (A3).
	storeDir, failRes := ensureStoreDir(project)
	if failRes != nil {
		return *failRes
	}

	// Step 0 (A3-1): compute prefix high-water mark across (a) all worktrees,
	// (b) per-clone high-water file, and (c) configured floor, then N = H + 1.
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

	// Step 1 (A3-1): under entry-write.lock, read the store listing once and
	// compute stage-4 problems before vs after adding the new entry via the
	// single store validator (A1). Refuse with store.dir / id=nil on any new
	// problem (A7) before advancing the high-water file.
	storeFiles, failRes := readStoreFiles(ctx, project)
	if failRes != nil {
		return *failRes
	}
	if newProbs := newStoreProblemsAfterEdit(project.Store, storeFiles, fileName, nil, content); len(newProbs) > 0 {
		return createProblemsResult(project.Store.Dir, newProbs[0].Code, newProbs, project.IDPrefix)
	}

	// Step 2 (A3-1): persist N\n to <git-common-dir>/aira/high-water/<PREFIX>
	// before creating or linking the entry file so a later crash leaves a gap
	// rather than a reissue.
	if failRes := writeHighWaterFile(project.CommonDir, prefix, nextNum); failRes != nil {
		return *failRes
	}

	// Step 3: sweep any leftover temp files from a killed prior writer (R4),
	// write to a dot-temp file in store.dir, fsync, link(2) to target, then
	// unlink temp file and best-effort sync store.dir.
	sweepStaleEntryTempFiles(storeDir)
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
	_ = syncDirErr(storeDir)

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

// covers: AIRA-403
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

	// (b) Read per-clone high-water file <git-common-dir>/aira/high-water/<PREFIX>.
	hwHigh, failRes := readHighWaterFile(project.CommonDir, prefix)
	if failRes != nil {
		return 0, failRes
	}
	if hwHigh > highWater {
		highWater = hwHigh
	}

	// (c) Configured floor in current worktree's .aira/config.
	if floor, ok := project.Store.Floors[prefix]; ok && int64(floor) > highWater {
		highWater = int64(floor)
	}

	return highWater, nil
}

// readHighWaterFile reads and strictly validates
// <git-common-dir>/aira/high-water/<PREFIX> (A3-1). An absent file returns 0
// with no error; any non-regular file, read error, or byte format outside
// positive int64 decimal digits with no leading zero and exactly one LF is
// refused with E_ALLOCATION_UNSAFE naming aira/high-water/<PREFIX> and stating
// the recovery: delete it, or write the highest number this clone issued and
// an LF. Deleting it after the worktrees that held its numbers are gone
// reissues them (O3).
// covers: AIRA-403
func readHighWaterFile(commonDir, prefix string) (int64, *Result) {
	hwPath := filepath.Join(commonDir, "aira", "high-water", prefix)
	hwRel := "aira/high-water/" + prefix
	refuse := func(reason string) *Result {
		res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: invalid high-water file %s (%s); to recover, delete %s or write the highest number this clone issued, then LF", CodeAllocationUnsafe, hwRel, reason, hwRel))
		return &res
	}

	info, err := os.Lstat(hwPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if errors.Is(err, syscall.ENOTDIR) {
			res := errorResult(CodeAllocationUnsafe, fmt.Sprintf("%s: cannot read high-water file %s: aira/high-water is not a directory; delete aira/high-water to recover", CodeAllocationUnsafe, hwRel))
			return 0, &res
		}
		return 0, refuse(fmt.Sprintf("lstat failed: %v", err))
	}
	if !info.Mode().IsRegular() {
		return 0, refuse("not a regular file")
	}

	f, err := os.OpenFile(hwPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, refuse(fmt.Sprintf("open failed: %v", err))
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 64))
	closeErr := f.Close()
	if readErr != nil {
		return 0, refuse(fmt.Sprintf("read failed: %v", readErr))
	}
	if closeErr != nil {
		return 0, refuse(fmt.Sprintf("close failed: %v", closeErr))
	}
	if len(raw) < 2 || raw[len(raw)-1] != '\n' {
		return 0, refuse("expected positive decimal integer followed by a single LF")
	}
	digits := raw[:len(raw)-1]
	if digits[0] < '1' || digits[0] > '9' {
		return 0, refuse("expected positive decimal integer with no leading zero")
	}
	for i := 1; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, refuse("expected decimal digits followed by a single LF")
		}
	}
	n, err := strconv.ParseInt(string(digits), 10, 64)
	if err != nil || n <= 0 {
		return 0, refuse("value overflows int64")
	}
	return n, nil
}

// writeHighWaterFile atomically persists "<n>\n" to
// <git-common-dir>/aira/high-water/<PREFIX> under entry-write.lock (A3-1).
// Any failure returns E_INTERNAL (exit 4).
// covers: AIRA-403
func writeHighWaterFile(commonDir, prefix string, n int64) *Result {
	airaDir := filepath.Join(commonDir, "aira")
	hwDir := filepath.Join(airaDir, "high-water")
	createdDir := false
	if _, err := os.Stat(hwDir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: stat high-water directory: %v", err))
			return &res
		}
		if mkErr := os.MkdirAll(hwDir, 0o755); mkErr != nil {
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: create high-water directory: %v", mkErr))
			return &res
		}
		createdDir = true
	}

	tmpPath := filepath.Join(hwDir, prefix+".tmp")
	finalPath := filepath.Join(hwDir, prefix)
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: open high-water temp file: %v", err))
		return &res
	}
	payload := strconv.FormatInt(n, 10) + "\n"
	if _, err := io.WriteString(f, payload); err != nil {
		_ = f.Close()
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: write high-water temp file: %v", err))
		return &res
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: fsync high-water temp file: %v", err))
		return &res
	}
	if err := f.Close(); err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: close high-water temp file: %v", err))
		return &res
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: rename high-water file: %v", err))
		return &res
	}
	if err := syncDirErr(hwDir); err != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: fsync high-water directory: %v", err))
		return &res
	}
	if createdDir {
		if err := syncDirErr(airaDir); err != nil {
			res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: fsync aira directory: %v", err))
			return &res
		}
	}
	return nil
}

// covers: AIRA-403
func runGit(ctx context.Context, root string, args ...string) (stdout, stderr string, err error) {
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
	if runErr != nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return outBuf.String(), errBuf.String(), fmt.Errorf("git timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	return outBuf.String(), errBuf.String(), runErr
}

func listWorktreePaths(ctx context.Context, root string) ([]string, error) {
	stdout, stderr, err := runGit(ctx, root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, fmt.Errorf("git worktree list failed: %v (%s)", err, strings.TrimSpace(stderr))
	}
	paths := parseWorktreePorcelainZ(stdout)
	if len(paths) == 0 {
		return nil, errors.New("git worktree list printed no worktree record")
	}
	return paths, nil
}

// parseWorktreePorcelainZ returns the path of every `worktree <path>` record
// of `git worktree list --porcelain -z` and reads no label: a `bare` or
// `prunable` worktree can still hold a store, and skipping one could reissue a
// number (A4-1).
func parseWorktreePorcelainZ(raw string) []string {
	var paths []string
	for _, tok := range strings.Split(raw, "\x00") {
		if p, ok := strings.CutPrefix(tok, "worktree "); ok {
			paths = append(paths, p)
		}
	}
	return paths
}

const worktreeStoreRecovery = "make the directory readable (permissions, mount); run 'git worktree prune' only if that worktree is gone for good with no unlanded entries, because a pruned worktree is no longer scanned"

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
			return 0, fmt.Errorf("cannot open worktree store %s: %v; %s", dir, openErr, worktreeStoreRecovery)
		}
		names, readErr := f.Readdirnames(-1)
		_ = f.Close()
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, syscall.ENOTDIR) {
				return 0, nil
			}
			return 0, fmt.Errorf("cannot list worktree store %s: %v; %s", dir, readErr, worktreeStoreRecovery)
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
				if containsImpliedPrefixToken(name, project.IDPrefix) {
					return selectorError("set", "unknown option")
				}
				return selectorError("set", fmt.Sprintf("unknown option %q", name))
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

	prefix, _, _, _ := domain.ParseEntryID(id)
	cls, hasCls := project.Store.ClassForPrefix(prefix)
	relPath := path.Join(project.Store.Dir, id+".md")

	op := domain.EntryEditOp{}
	seenSet := make(map[string]bool, len(editArgs))
	seenUnset := make(map[string]bool, len(unsets))
	for _, key := range unsets {
		if seenUnset[key] {
			prob := domain.EntryProblem{
				Path:    relPath,
				ID:      &id,
				Code:    domain.CodeEntryKey,
				Message: fmt.Sprintf("duplicate key %q", key),
			}
			return problemsErrorResult(domain.CodeEntryKey, []domain.EntryProblem{prob}, project.IDPrefix)
		}
		seenUnset[key] = true
		op.Unset = append(op.Unset, key)
	}
	for _, raw := range editArgs {
		lhs, rhs, hasEq := strings.Cut(raw, "=")
		if !hasEq || lhs == "" {
			if containsImpliedPrefixToken(raw, project.IDPrefix) {
				return selectorError("set", "malformed edit (expected key=value, key+=token, or key-=token)")
			}
			return selectorError("set", fmt.Sprintf("malformed edit %q (expected key=value, key+=token, or key-=token)", raw))
		}
		switch {
		case strings.HasSuffix(lhs, "+"):
			key := lhs[:len(lhs)-1]
			if key == "" {
				if containsImpliedPrefixToken(raw, project.IDPrefix) {
					return selectorError("set", "malformed edit (missing key name)")
				}
				return selectorError("set", fmt.Sprintf("malformed edit %q (missing key name)", raw))
			}
			op.Append = append(op.Append, [2]string{key, rhs})
		case strings.HasSuffix(lhs, "-"):
			key := lhs[:len(lhs)-1]
			if key == "" {
				if containsImpliedPrefixToken(raw, project.IDPrefix) {
					return selectorError("set", "malformed edit (missing key name)")
				}
				return selectorError("set", fmt.Sprintf("malformed edit %q (missing key name)", raw))
			}
			op.Remove = append(op.Remove, [2]string{key, rhs})
		default:
			if seenSet[lhs] || seenUnset[lhs] {
				prob := domain.EntryProblem{
					Path:    relPath,
					ID:      &id,
					Code:    domain.CodeEntryKey,
					Message: fmt.Sprintf("duplicate key %q", lhs),
				}
				return problemsErrorResult(domain.CodeEntryKey, []domain.EntryProblem{prob}, project.IDPrefix)
			}
			seenSet[lhs] = true
			if hasCls {
				if keyCfg, _, ok := cls.KeyByName(lhs); ok && keyCfg.Type == "id" {
					if canon, ok := canonicalizeInputID(rhs, project.IDPrefix); ok {
						rhs = canon
					}
				}
			}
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
			if containsImpliedPrefixToken(name, project.IDPrefix) {
				return selectorError("mv", "unknown option")
			}
			return selectorError("mv", fmt.Sprintf("unknown option %q", name))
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
				if containsImpliedPrefixToken(name, project.IDPrefix) {
					return selectorError("note", "unknown option")
				}
				return selectorError("note", fmt.Sprintf("unknown option %q", name))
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

	// Read note body BEFORE acquiring entry-write.lock.
	rawNote, failRes := readBodyFile(bodyFile, stdin, project.IDPrefix)
	if failRes != nil {
		return *failRes
	}

	op := domain.EntryEditOp{Note: &rawNote}
	return applyAtomicEntryEdit(ctx, project, id, op)
}

// applyAtomicEntryEdit runs the shared edit write path under the single
// store-wide <git-common-dir>/aira/locks/entry-write.lock (A1):
//  1. acquire entry-write.lock and verify store.dir (no symlink components);
//  2. read target file and record SHA-256 digest;
//  3. verify stages 1-2 (else E_ENTRY_INVALID, exit 1), apply op, verify
//     --unset targets exist (O4), and verify stages 1-3;
//  4. read the store listing once and compare stage-4 problems before/after
//     via domain.ValidateEntryStore (A1);
//  5. write dot-temp file in store.dir and fsync;
//  6. re-read original and compare SHA-256 digest (else E_WRITE_CONFLICT, exit 1);
//  7. rename temp file atomically over the original.
func applyAtomicEntryEdit(ctx context.Context, project Project, id string, op domain.EntryEditOp) Result {
	release, lockErr := acquireEntryLock(ctx, project.CommonDir)
	if lockErr != nil {
		return *lockErr
	}
	defer release()

	storeDir, failRes := ensureStoreDir(project)
	if failRes != nil {
		return *failRes
	}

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
		clean := redactImpliedPrefixProblems(editRes.Problems, project.IDPrefix)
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

	beforeParsed := domain.ParseEntry(project.Store, fileName, beforeBytes)
	// O4: unsetting an absent (but valid & allowed) key returns E_NOT_FOUND.
	for _, key := range op.Unset {
		if _, present := beforeParsed.FieldValue(key); !present {
			prob := domain.EntryProblem{
				Path:    relPath,
				ID:      &id,
				Code:    "E_NOT_FOUND",
				Message: fmt.Sprintf("key %q is not present on %s", key, id),
			}
			return problemsErrorResult("E_NOT_FOUND", []domain.EntryProblem{prob}, project.IDPrefix)
		}
	}

	// Stage-4 check under entry-write.lock: read the store listing once and
	// refuse if the after set holds any stage-4 (path, code) pair absent before (R3).
	storeFiles, failRes := readStoreFiles(ctx, project)
	if failRes != nil {
		return *failRes
	}
	if newStage4 := newStoreProblemsAfterEdit(project.Store, storeFiles, fileName, beforeBytes, editRes.After); len(newStage4) > 0 {
		return problemsErrorResult(newStage4[0].Code, newStage4, project.IDPrefix)
	}

	// Sweep leftover temp files from any killed prior writer (R4), then write
	// dot-temp file in store.dir and fsync.
	sweepStaleEntryTempFiles(storeDir)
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
	_ = syncDirErr(storeDir)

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

type problemKey struct {
	path string
	code string
}

// newStoreProblemsAfterEdit evaluates stage-4 cross-entry problems before and
// after replacing (or adding, when beforeBytes is nil) fileName with afterBytes
// via domain.ValidateEntryStoreStage4, returning every stage-4 problem in the
// after set whose (path, code) pair was not present in the before set (R3).
// covers: AIRA-403
func newStoreProblemsAfterEdit(
	cfg domain.EntryStoreConfig,
	files []domain.EntryStoreFile,
	fileName string,
	beforeBytes []byte,
	afterBytes []byte,
) []domain.EntryProblem {
	beforeFiles := make([]domain.EntryStoreFile, len(files))
	copy(beforeFiles, files)
	targetIdx := -1
	if beforeBytes != nil {
		for i := range beforeFiles {
			if beforeFiles[i].Name == fileName {
				targetIdx = i
				beforeFiles[i].Data = beforeBytes
				beforeFiles[i].IsRegular = true
				break
			}
		}
	}

	afterFiles := make([]domain.EntryStoreFile, len(beforeFiles), len(beforeFiles)+1)
	copy(afterFiles, beforeFiles)
	if targetIdx >= 0 {
		afterFiles[targetIdx].Data = afterBytes
	} else {
		afterFiles = append(afterFiles, domain.EntryStoreFile{
			Name:      fileName,
			IsRegular: true,
			Data:      afterBytes,
		})
	}

	beforeStage4 := domain.ValidateEntryStoreStage4(cfg, beforeFiles)
	afterStage4 := domain.ValidateEntryStoreStage4(cfg, afterFiles)

	beforeSet := make(map[problemKey]bool, len(beforeStage4))
	for _, p := range beforeStage4 {
		beforeSet[problemKey{path: p.Path, code: p.Code}] = true
	}

	var added []domain.EntryProblem
	for _, p := range afterStage4 {
		if !beforeSet[problemKey{path: p.Path, code: p.Code}] {
			added = append(added, p)
		}
	}
	return added
}
