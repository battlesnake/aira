package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

type CommandKeySource string

const (
	CommandKeyLabel             CommandKeySource = "label"
	CommandKeyProgramSubcommand CommandKeySource = "program-subcommand"
	CommandKeyProgram           CommandKeySource = "program"
)

var commandFamilies = map[string]bool{
	"git": true, "go": true, "python": true, "python3": true, "uv": true,
	"cargo": true, "npm": true, "pnpm": true, "yarn": true, "bun": true, "make": true,
	"just": true, "bazel": true, "docker": true, "kubectl": true, "aira": true,
}

// genericShellsAndInterpreters names bare shell/interpreter binaries that must
// never produce a shared repo-wide command_key fallback when invoked without a
// specific subcommand/module/script (e.g. `sh -c`, `bash -c`, `python3 -c`), so
// unrelated inline scripts never pool sizing history together.
var genericShellsAndInterpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true,
	"python": true, "python3": true,
}

func isPythonProgram(program string) bool {
	if program == "python" || program == "python3" {
		return true
	}
	if !strings.HasPrefix(program, "python3.") {
		return false
	}
	ver := program[len("python3."):]
	if ver == "" {
		return false
	}
	for i := 0; i < len(ver); i++ {
		if ver[i] < '0' || ver[i] > '9' {
			return false
		}
	}
	return true
}

func isGenericShellOrInterpreter(program string) bool {
	return genericShellsAndInterpreters[program] || isPythonProgram(program)
}

var valueConsumingWrapperFlags = map[string]map[string]bool{
	"git":     {"-C": true, "-c": true, "--git-dir": true, "--work-tree": true},
	"go":      {"-C": true},
	"python":  {"-W": true, "-X": true, "--check-hash-based-pycs": true},
	"python3": {"-W": true, "-X": true, "--check-hash-based-pycs": true},
	"cargo":   {"--color": true, "--config": true, "--manifest-path": true, "-Z": true},
	"make":    {"-C": true, "-f": true, "-j": true},
	"uv":      {"--directory": true, "--project": true},
	"npm":     {"--prefix": true, "-C": true},
	"pnpm":    {"--dir": true, "-C": true},
	"yarn":    {"--cwd": true},
	"docker":  {"-H": true, "--context": true},
	"kubectl": {"-n": true, "--namespace": true, "--context": true},
}

// NormaliseCommandKey produces a stable command family key from a confined
// command's argv (or explicit label when supplied), stripping standard launch
// wrappers such as env, nohup, and timeout.
func NormaliseCommandKey(argv []string, explicitLabel string) (string, CommandKeySource) {
	tokens := stripCommandWrappers(argv)
	program := "unknown"
	if len(tokens) > 0 {
		if base := strings.TrimSpace(filepath.Base(tokens[0])); base != "" && base != "." && base != string(filepath.Separator) {
			program = base
		}
	}
	if label := strings.TrimSpace(explicitLabel); label != "" {
		return label, CommandKeyLabel
	}
	if commandFamilies[program] || isPythonProgram(program) {
		if sub := findSubcommand(program, tokens[1:]); sub != "" {
			return program + " " + sub, CommandKeyProgramSubcommand
		}
	}
	return program, CommandKeyProgram
}

func stripCommandWrappers(argv []string) []string {
	tokens := argv
	for len(tokens) > 0 {
		base := filepath.Base(tokens[0])
		switch base {
		case "env", "nohup":
			i := 1
			for i < len(tokens) {
				if tokens[i] == "--" {
					i++
					break
				}
				if base == "env" && (tokens[i] == "-u" || tokens[i] == "--unset" || tokens[i] == "-C" || tokens[i] == "--chdir") && i+1 < len(tokens) {
					i += 2
					continue
				}
				if strings.HasPrefix(tokens[i], "-") || (base == "env" && isEnvAssignment(tokens[i])) {
					i++
					continue
				}
				break
			}
			if i >= len(tokens) {
				return tokens
			}
			tokens = tokens[i:]
		case "timeout":
			i := 1
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				if (tokens[i] == "-k" || tokens[i] == "-s" || tokens[i] == "--kill-after" || tokens[i] == "--signal") && i+1 < len(tokens) {
					i += 2
					continue
				}
				i++
			}
			if i+1 >= len(tokens) {
				return tokens
			}
			tokens = tokens[i+1:]
		default:
			return tokens
		}
	}
	return tokens
}

func isEnvAssignment(token string) bool {
	eq := strings.IndexByte(token, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := token[i]
		if (i == 0 && c >= '0' && c <= '9') || !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func findSubcommand(program string, rest []string) string {
	isPython := isPythonProgram(program)
	consuming := valueConsumingWrapperFlags[program]
	if isPython && consuming == nil {
		consuming = valueConsumingWrapperFlags["python3"]
	}
	for i := 0; i < len(rest); i++ {
		token := rest[i]
		if token == "--" || token == "-" {
			return ""
		}
		if isPython {
			if token == "-c" || strings.HasPrefix(token, "-c") {
				return ""
			}
			if token == "-m" {
				if i+1 < len(rest) && isCommandToken(rest[i+1]) {
					return "-m " + rest[i+1]
				}
				return ""
			}
		}
		if program == "cargo" && strings.HasPrefix(token, "+") && len(token) > 1 {
			continue
		}
		if consuming[token] {
			i++
			continue
		}
		if strings.HasPrefix(token, "-") {
			continue
		}
		if isPython {
			base := filepath.Base(token)
			if len(base) > len(".py") && strings.HasSuffix(base, ".py") && isCommandToken(base) {
				return base
			}
			return ""
		}
		if isCommandToken(token) {
			return token
		}
		return ""
	}
	return ""
}

func isCommandToken(token string) bool {
	if token == "" || len(token) > 64 || strings.ContainsAny(token, "/\\ \t\r\n=") {
		return false
	}
	for _, r := range token {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// What RedactArgv writes in place of a value, and of the userinfo of a URL.
const (
	redactedValue    = "<redacted>"
	redactedUserinfo = "[REDACTED]"
)

// SignatureHidesAValue reports whether a ResourceSignature may stand for more than
// one command line: a value in it was redacted, so its history mixes the runs of
// every command line that differs only there.
//
// covers: AIRA-438
func SignatureHidesAValue(signature string) bool {
	return strings.Contains(signature, redactedValue) || strings.Contains(signature, redactedUserinfo)
}

// RedactArgv returns a copy of argv with common secret-bearing flags,
// assignments, HTTP auth/cookie headers and URL userinfo redacted (including
// inside multi-token shell strings). Every command line AIRA stores goes through
// it before it is written; the argv that is launched never does.
//
// covers: AIRA-418
func RedactArgv(argv []string) []string {
	redacted := make([]string, 0, len(argv))
	redactNext := false
	headerNext := false
	bearerNext := false
	for _, token := range argv {
		if redactNext {
			redacted = append(redacted, redactedValue)
			redactNext = false
			continue
		}
		if bearerNext {
			redacted = append(redacted, redactedValue)
			bearerNext = false
			continue
		}
		if headerNext {
			headerNext = false
			if hdr, ok := redactSensitiveHeaderValue(token); ok {
				redacted = append(redacted, hdr)
				continue
			}
		}
		out, nextSecret, nextHeader, nextBearer := redactSinglePreviewToken(token)
		redactNext = nextSecret
		headerNext = nextHeader
		bearerNext = nextBearer
		redacted = append(redacted, out)
	}
	return redacted
}

func redactSinglePreviewToken(token string) (out string, redactNext, headerNext, bearerNext bool) {
	trimmedQuotes, quote := stripMatchingOuterQuotes(token)
	lowerTrimmed := strings.ToLower(trimmedQuotes)
	if trimmedQuotes == "-H" || lowerTrimmed == "--header" {
		return token, false, true, false
	}
	if strings.EqualFold(trimmedQuotes, "bearer") {
		return token, false, false, true
	}
	if strings.HasPrefix(trimmedQuotes, "-H") && len(trimmedQuotes) > 2 {
		sep := ""
		rest := trimmedQuotes[2:]
		if strings.HasPrefix(rest, "=") {
			sep = "="
			rest = rest[1:]
		}
		if hdr, ok := redactSensitiveHeaderValue(rest); ok {
			return quote + "-H" + sep + hdr + quote, false, false, false
		}
	}
	if strings.HasPrefix(lowerTrimmed, "--header=") {
		prefix := trimmedQuotes[:len("--header=")]
		rest := trimmedQuotes[len("--header="):]
		if hdr, ok := redactSensitiveHeaderValue(rest); ok {
			return quote + prefix + hdr + quote, false, false, false
		}
	}
	if colon := strings.IndexByte(trimmedQuotes, ':'); colon > 0 &&
		!strings.ContainsAny(trimmedQuotes[:colon], " \t/\\=") &&
		!(colon+2 < len(trimmedQuotes) && trimmedQuotes[colon:colon+3] == "://") {
		if hdr, ok := redactSensitiveHeaderValue(token); ok {
			return hdr, false, false, false
		}
	}

	// Check KEY=VAL or --flag=VAL (preserving optional trailing ';').
	coreToken, trailingSemi := strings.CutSuffix(trimmedQuotes, ";")
	if key, val, ok := strings.Cut(coreToken, "="); ok {
		cleanKey := strings.TrimLeft(strings.ToLower(key), "-")
		if cleanKey != "" && !strings.ContainsAny(cleanKey, " \t\r\n/\\:'\"") && isSensitiveName(cleanKey) {
			semi := ""
			if trailingSemi {
				semi = ";"
			}
			return quote + key + "=" + redactedValue + semi + quote, false, false, false
		}
		if hdr, hok := redactSensitiveHeaderValue(val); hok {
			semi := ""
			if trailingSemi {
				semi = ";"
			}
			return quote + key + "=" + hdr + semi + quote, false, false, false
		}
	}

	if strings.HasPrefix(lowerTrimmed, "-") && !strings.Contains(lowerTrimmed, "=") && isSensitiveName(strings.TrimLeft(lowerTrimmed, "-")) {
		return token, true, false, false
	}

	if strings.ContainsAny(trimmedQuotes, " \t\r\n") {
		rebuilt := redactShellString(trimmedQuotes)
		return quote + redactURLUserinfo(rebuilt) + quote, false, false, false
	}

	return redactURLUserinfo(token), false, false, false
}

func redactShellString(script string) string {
	type span struct {
		sep   string
		token string
	}
	var spans []span
	i := 0
	for i < len(script) {
		sepStart := i
		for i < len(script) && (script[i] == ' ' || script[i] == '\t' || script[i] == '\r' || script[i] == '\n') {
			i++
		}
		sep := script[sepStart:i]
		if i >= len(script) {
			spans = append(spans, span{sep: sep})
			break
		}
		tokStart := i
		var inQuote byte
		for i < len(script) {
			ch := script[i]
			if inQuote != 0 {
				if ch == '\\' && inQuote == '"' && i+1 < len(script) {
					i += 2
					continue
				}
				if ch == inQuote {
					inQuote = 0
				}
				i++
				continue
			}
			if ch == '\'' || ch == '"' {
				inQuote = ch
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
				break
			}
			i++
		}
		spans = append(spans, span{sep: sep, token: script[tokStart:i]})
	}

	tokens := make([]string, 0, len(spans))
	for _, sp := range spans {
		if sp.token != "" {
			tokens = append(tokens, sp.token)
		}
	}
	if len(tokens) == 1 && tokens[0] == script && strings.ContainsAny(script, " \t\r\n") {
		// The only whitespace is inside quotes (`X='a b'`), so splitting gained
		// nothing and handing the token back would recurse for ever.
		return redactQuotedParts(script)
	}
	redactedTokens := RedactArgv(tokens)
	var b strings.Builder
	b.Grow(len(script))
	ti := 0
	for _, sp := range spans {
		b.WriteString(sp.sep)
		if sp.token != "" {
			b.WriteString(redactedTokens[ti])
			ti++
		}
	}
	return b.String()
}

// redactQuotedParts redacts the contents of each quoted part of one shell word.
func redactQuotedParts(word string) string {
	var b strings.Builder
	b.Grow(len(word))
	for i := 0; i < len(word); {
		quote := word[i]
		b.WriteByte(quote)
		i++
		if quote != '\'' && quote != '"' {
			continue
		}
		start := i
		for i < len(word) && word[i] != quote {
			if word[i] == '\\' && quote == '"' && i+1 < len(word) {
				i++
			}
			i++
		}
		b.WriteString(redactShellString(word[start:i]))
	}
	return b.String()
}

func stripMatchingOuterQuotes(s string) (string, string) {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1], s[:1]
	}
	return s, ""
}

func redactSensitiveHeaderValue(val string) (string, bool) {
	inner, quote := stripMatchingOuterQuotes(val)
	lower := strings.ToLower(inner)
	if !strings.Contains(lower, "authorization:") && !strings.Contains(lower, "cookie:") && !strings.Contains(lower, "bearer ") {
		return val, false
	}
	if colon := strings.IndexByte(inner, ':'); colon >= 0 {
		return quote + inner[:colon+1] + " " + redactedValue + quote, true
	}
	if idx := strings.Index(lower, "bearer "); idx >= 0 {
		return quote + inner[:idx+len("bearer ")] + redactedValue + quote, true
	}
	return quote + redactedValue + quote, true
}

func redactURLUserinfo(s string) string {
	if !strings.Contains(s, "://") || !strings.Contains(s, "@") {
		return s
	}
	var out strings.Builder
	rest := s
	for {
		idx := strings.Index(rest, "://")
		if idx < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:idx+3])
		rest = rest[idx+3:]
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case '/', '?', '#', ' ', '\t', '\r', '\n', '"', '\'', ';':
				end = i
				i = len(rest)
			}
		}
		authority := rest[:end]
		if at := strings.LastIndexByte(authority, '@'); at > 0 && authority[:at] != redactedUserinfo {
			out.WriteString(redactedUserinfo + "@")
			out.WriteString(authority[at+1:])
		} else {
			out.WriteString(authority)
		}
		rest = rest[end:]
	}
	return out.String()
}

func isSensitiveName(name string) bool {
	for _, marker := range []string{"key", "token", "secret", "password", "passwd", "auth", "bearer", "cookie"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// CommandArgvDigest computes a canonical SHA-256 hex digest over length-prefixed
// argv tokens so distinct token boundaries never collide.
func CommandArgvDigest(argv []string) string {
	hash := sha256.New()
	for _, item := range argv {
		var length [8]byte
		n := uint64(len(item))
		for i := 7; i >= 0; i-- {
			length[i] = byte(n)
			n >>= 8
		}
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(item))
	}
	return hex.EncodeToString(hash.Sum(nil))
}
