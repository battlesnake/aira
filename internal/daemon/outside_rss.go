package daemon

import (
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"aira/internal/runner"
)

const (
	defaultOutsideRSSProcRoot = "/proc"
	defaultOutsideRSSMinBytes = int64(64 << 20)
	defaultOutsideRSSLimit    = 3
	outsideRSSCommMaxRunes    = 32
)

// scanOutsideSliceRSS walks numeric PID directories under procRoot and returns
// the top limit processes outside sliceRelPath whose resident set size is at
// least minBytes, sorted descending by RSSBytes with ascending PID tie-break.
// Per-PID read errors (exited processes or permission denied) are silently
// skipped so the scan never errors or blocks.
func scanOutsideSliceRSS(procRoot, sliceRelPath string, minBytes int64, limit int) []runner.ConfineOutsideConsumer {
	if strings.TrimSpace(procRoot) == "" {
		procRoot = defaultOutsideRSSProcRoot
	}
	if minBytes <= 0 {
		minBytes = defaultOutsideRSSMinBytes
	}
	if limit <= 0 {
		limit = defaultOutsideRSSLimit
	}
	normSlice := normalizeCgroupRelPath(sliceRelPath)
	if normSlice == "" || normSlice == "/" {
		// Cannot distinguish inside-slice processes without a valid non-root slice
		// path; fail closed rather than misattributing slice processes as outside.
		return nil
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	pageSize := int64(os.Getpagesize())
	if pageSize <= 0 {
		return nil
	}

	var consumers []runner.ConfineOutsideConsumer
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, ok := parseNumericPID(entry.Name())
		if !ok {
			continue
		}
		pidDir := filepath.Join(procRoot, entry.Name())

		cgroupData, err := os.ReadFile(filepath.Join(pidDir, "cgroup"))
		if err != nil {
			continue
		}
		cgPath, ok := parseProcCgroupV2Path(cgroupData)
		if !ok || isWithinCgroupSlice(cgPath, normSlice) {
			continue
		}

		statmData, err := os.ReadFile(filepath.Join(pidDir, "statm"))
		if err != nil {
			continue
		}
		rssBytes, ok := parseProcStatmRSS(statmData, pageSize)
		if !ok || rssBytes == 0 || rssBytes < minBytes {
			continue
		}

		commData, err := os.ReadFile(filepath.Join(pidDir, "comm"))
		if err != nil {
			continue
		}
		comm := sanitizeOutsideComm(string(commData))
		consumers = append(consumers, runner.ConfineOutsideConsumer{
			PID:      pid,
			Comm:     comm,
			RSSBytes: rssBytes,
		})
	}
	if len(consumers) == 0 {
		return nil
	}
	sort.Slice(consumers, func(i, j int) bool {
		if consumers[i].RSSBytes != consumers[j].RSSBytes {
			return consumers[i].RSSBytes > consumers[j].RSSBytes
		}
		return consumers[i].PID < consumers[j].PID
	})
	if len(consumers) > limit {
		consumers = consumers[:limit]
	}
	return consumers
}

func parseNumericPID(name string) (int, bool) {
	if name == "" {
		return 0, false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return 0, false
		}
	}
	pid, err := strconv.Atoi(name)
	if err != nil || pid <= 0 || strconv.Itoa(pid) != name {
		return 0, false
	}
	return pid, true
}

func normalizeCgroupRelPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return path.Clean("/" + strings.TrimLeft(trimmed, "/"))
}

func parseProcCgroupV2Path(data []byte) (string, bool) {
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "0::") {
			continue
		}
		norm := normalizeCgroupRelPath(strings.TrimPrefix(line, "0::"))
		if norm == "" {
			return "", false
		}
		return norm, true
	}
	return "", false
}

func isWithinCgroupSlice(procCG, normSlice string) bool {
	if normSlice == "" || normSlice == "/" {
		return true
	}
	return procCG == normSlice || strings.HasPrefix(procCG, normSlice+"/")
}

func parseProcStatmRSS(data []byte, pageSize int64) (int64, bool) {
	if pageSize <= 0 {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages <= 0 || pages > math.MaxInt64/pageSize {
		return 0, false
	}
	return pages * pageSize, true
}

func sanitizeOutsideComm(raw string) string {
	trimmed := strings.TrimRight(raw, "\r\n")
	var b strings.Builder
	for _, r := range trimmed {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			b.WriteString(strconv.QuoteRune(r))
		} else {
			b.WriteRune(r)
		}
	}
	runes := []rune(b.String())
	if len(runes) > outsideRSSCommMaxRunes {
		return string(runes[:outsideRSSCommMaxRunes])
	}
	return string(runes)
}

func sliceRelPathFromCgroupRoot(mount, slicePath string) string {
	mount = strings.TrimSpace(mount)
	slicePath = strings.TrimSpace(slicePath)
	if mount == "" || slicePath == "" {
		return ""
	}
	if resolvedMount, err := filepath.EvalSymlinks(mount); err == nil {
		mount = resolvedMount
	}
	if resolvedSlice, err := filepath.EvalSymlinks(slicePath); err == nil {
		slicePath = resolvedSlice
	}
	rel, err := filepath.Rel(filepath.Clean(mount), filepath.Clean(slicePath))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return "/" + filepath.ToSlash(rel)
}
