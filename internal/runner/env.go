package runner

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const ConfineCPUEnvShapedMarker = "AIRA_CONFINE_CPU_ENV_SHAPED"

var confineCPUParallelismEnvKeys = []string{
	"GOMAXPROCS",
	"CARGO_BUILD_JOBS",
	"RAYON_NUM_THREADS",
	"CMAKE_BUILD_PARALLEL_LEVEL",
	"NUMEXPR_MAX_THREADS",
}

func scanConfineCPUEnvironment(env []string) (lastVal map[string]string, shapedVal map[string]string) {
	lastVal = make(map[string]string, len(env))
	shapedVal = map[string]string{}
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if key == ConfineCPUEnvShapedMarker {
			shapedVal = map[string]string{}
			for _, item := range strings.Split(val, ",") {
				trimmed := strings.TrimSpace(item)
				if trimmed == "" {
					continue
				}
				if k, v, hasEq := strings.Cut(trimmed, "="); hasEq && k != "" {
					shapedVal[k] = v
				}
			}
			continue
		}
		lastVal[key] = val
	}
	return lastVal, shapedVal
}

// AppendConfineCPUEnvironment sets build/runtime parallelism environment variables
// to max(1, grantedCPU) for any target variable that is either unset in env or
// whose current value matches an inherited AIRA_CONFINE_CPU_ENV_SHAPED KEY=VAL
// marker, updating the marker to the KEY=VAL pairs shaped by AIRA (AIRA-386 §5.2).
func AppendConfineCPUEnvironment(env []string, grantedCPU int64) []string {
	if grantedCPU < 1 {
		grantedCPU = 1
	}
	threads := strconv.FormatInt(grantedCPU, 10)
	lastVal, shapedVal := scanConfineCPUEnvironment(env)
	result := append([]string(nil), env...)
	var shapedNow []string
	for _, key := range confineCPUParallelismEnvKeys {
		cur, isPresent := lastVal[key]
		markedVal, isMarked := shapedVal[key]
		if !isPresent || (isMarked && cur == markedVal) {
			result = setEnvKeyValue(result, key, threads)
			shapedNow = append(shapedNow, key+"="+threads)
		}
	}
	if len(shapedNow) > 0 {
		result = setEnvKeyValue(result, ConfineCPUEnvShapedMarker, strings.Join(shapedNow, ","))
	} else {
		result = dropEnvKey(result, ConfineCPUEnvShapedMarker)
	}
	return result
}

// StripConfineCPUEnvironment removes AIRA_CONFINE_CPU_ENV_SHAPED and any
// parallelism environment variable whose current value matches the marker's
// KEY=VAL pair, preserving caller-overridden values.
func StripConfineCPUEnvironment(env []string) []string {
	lastVal, shapedVal := scanConfineCPUEnvironment(env)
	result := dropEnvKey(env, ConfineCPUEnvShapedMarker)
	for _, key := range confineCPUParallelismEnvKeys {
		cur, isPresent := lastVal[key]
		markedVal, isMarked := shapedVal[key]
		if isPresent && isMarked && cur == markedVal {
			result = dropEnvKey(result, key)
		}
	}
	return result
}

func setEnvKeyValue(env []string, key, value string) []string {
	out := dropEnvKey(env, key)
	return append(out, key+"="+value)
}

func dropEnvKey(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func EnvDigest(entries []EnvEntry) (string, error) {
	seen := make(map[string]struct{}, len(entries))
	ordered := append([]EnvEntry(nil), entries...)
	for _, e := range ordered {
		key := string(e.Key)
		if key == "" || strings.ContainsRune(key, '=') {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: invalid environment key %q", key)
		}
		if _, ok := seen[key]; ok {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: duplicate environment key %q", key)
		}
		seen[key] = struct{}{}
	}
	sort.Slice(ordered, func(i, j int) bool { return string(ordered[i].Key) < string(ordered[j].Key) })
	h := sha256.New()
	var buf [binary.MaxVarintLen64]byte
	for _, e := range ordered {
		n := binary.PutUvarint(buf[:], uint64(len(e.Key)))
		_, _ = h.Write(buf[:n])
		_, _ = h.Write(e.Key)
		n = binary.PutUvarint(buf[:], uint64(len(e.Value)))
		_, _ = h.Write(buf[:n])
		_, _ = h.Write(e.Value)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
