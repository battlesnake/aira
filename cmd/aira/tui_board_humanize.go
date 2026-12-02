package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type boardHumanizeState struct {
	ID         string
	State      string
	PlainTitle string
	PlainBody  string
	Shown      bool
}

type boardHumanizeResult struct {
	PlainTitle string `json:"plain_title"`
	PlainBody  string `json:"plain_body"`
	Code       string `json:"-"`
}

type boardTranslator func(ctx context.Context, id, title, body string) boardHumanizeResult

func boardHumanizeDisplay(id, origTitle, origBody string, h boardHumanizeState) (title, body, label string) {
	if h.ID != id || !h.Shown {
		return origTitle, origBody, ""
	}
	switch {
	case h.State == "ready":
		title, body = origTitle, origBody
		if strings.TrimSpace(h.PlainTitle) != "" {
			title = h.PlainTitle
		}
		if strings.TrimSpace(h.PlainBody) != "" {
			body = h.PlainBody
		}
		return title, body, "plain-English (AI)"
	case h.State == "loading":
		return origTitle, origBody, "translating…"
	case strings.HasPrefix(h.State, "unevaluated:"):
		return origTitle, origBody, "translation unavailable (" + strings.TrimPrefix(h.State, "unevaluated:") + ")"
	default:
		return origTitle, origBody, ""
	}
}

func boardHumanizeCacheKey(id, title, body string) string {
	sum := sha256.Sum256([]byte(id + "\x00" + title + "\x00" + body))
	return hex.EncodeToString(sum[:])
}

func boardHumanizePrompt(title, body string) string {
	desc := strings.TrimSpace(body)
	if desc == "" {
		desc = "(none)"
	}
	return "You are rewriting a software-project ticket into clear, human-readable English " +
		"for a technically literate reader — an undergraduate engineer or scientist, or a " +
		"technical manager — who does not know this codebase's internal jargon. Rewrite it in " +
		"plain, direct prose: keep ALL the technical meaning and detail, but unpack internal " +
		"jargon, shorthand, bare ticket-ID references, and dense compound phrasing into " +
		"readable language.\n\n" +
		"Rewrite the FULL description — do NOT condense it into a short summary. Preserve " +
		"every point the original makes; a long description yields a correspondingly full " +
		"rewrite. You may open the body with a one-sentence summary ONLY as a lead-in above " +
		"the full rewritten text, never as a replacement for it.\n\n" +
		"Output EXACTLY this and nothing else:\n" +
		"TITLE: <the ticket title, rewritten as one clear plain-English line>\n" +
		"BODY: <the full description, rewritten in clear readable English for the reader above>\n\n" +
		"Ticket to rewrite:\n" +
		"Title: " + strings.TrimSpace(title) + "\n" +
		"Description: " + desc + "\n"
}

func boardParseHumanizeOutput(raw string) (string, string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", ""
	}
	var kept, bodyLines []string
	title := ""
	inBody, markered := false, false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			continue
		}
		kept = append(kept, line)
		marker := strings.TrimLeft(trimmed, "#*> ")
		switch {
		case len(marker) >= len("TITLE:") && strings.EqualFold(marker[:len("TITLE:")], "TITLE:"):
			title = strings.TrimSpace(strings.Trim(strings.TrimSpace(marker[len("TITLE:"):]), "*"))
			markered, inBody = true, false
		case len(marker) >= len("BODY:") && strings.EqualFold(marker[:len("BODY:")], "BODY:"):
			bodyLines = append(bodyLines, strings.TrimSpace(strings.Trim(strings.TrimSpace(marker[len("BODY:"):]), "*")))
			markered, inBody = true, true
		case inBody:
			bodyLines = append(bodyLines, line)
		}
	}
	if markered {
		return title, strings.TrimSpace(strings.Join(bodyLines, "\n"))
	}
	for i, line := range kept {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(line), strings.TrimSpace(strings.Join(kept[i+1:], "\n"))
		}
	}
	return "", ""
}

func boardHumanizeCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		return ""
	}
	return filepath.Join(base, "aira", "humanized")
}

func boardHumanizeLoadCache(dir, key string) (boardHumanizeResult, bool) {
	if dir == "" {
		return boardHumanizeResult{}, false
	}
	data, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return boardHumanizeResult{}, false
	}
	var result boardHumanizeResult
	if json.Unmarshal(data, &result) != nil || (strings.TrimSpace(result.PlainTitle) == "" && strings.TrimSpace(result.PlainBody) == "") {
		return boardHumanizeResult{}, false
	}
	return result, true
}

func boardHumanizeStoreCache(dir, key string, result boardHumanizeResult) {
	if dir == "" || os.MkdirAll(dir, 0o755) != nil {
		return
	}
	if data, err := json.Marshal(result); err == nil {
		_ = os.WriteFile(filepath.Join(dir, key+".json"), data, 0o644)
	}
}

func newAgentmuxTranslator(dir string, argv []string) boardTranslator {
	return func(ctx context.Context, id, title, body string) boardHumanizeResult {
		key := boardHumanizeCacheKey(id, title, body)
		if cached, ok := boardHumanizeLoadCache(dir, key); ok {
			return cached
		}
		out, err := boardRunTranslator(ctx, argv, boardHumanizePrompt(title, body))
		if err != nil {
			return boardHumanizeResult{Code: "E_TUI_TRANSLATE_UNAVAILABLE"}
		}
		plainTitle, plainBody := boardParseHumanizeOutput(out)
		if strings.TrimSpace(plainTitle) == "" && strings.TrimSpace(plainBody) == "" {
			return boardHumanizeResult{Code: "E_TUI_DECODE"}
		}
		result := boardHumanizeResult{PlainTitle: plainTitle, PlainBody: plainBody}
		boardHumanizeStoreCache(dir, key, result)
		return result
	}
}

var boardTranslatorFactory = func() boardTranslator {
	return newAgentmuxTranslator(boardHumanizeCacheDir(), []string{
		"agentmux", "ask", "--provider", "deepseek", "--model", "deepseek-v4-flash", "--concise=false", "--timeout", "90s",
	})
}

func boardRunTranslator(ctx context.Context, argv []string, prompt string) (string, error) {
	if len(argv) == 0 {
		return "", exec.ErrNotFound
	}
	runCtx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	args := append(append([]string(nil), argv[1:]...), prompt)
	out, err := exec.CommandContext(runCtx, argv[0], args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}
