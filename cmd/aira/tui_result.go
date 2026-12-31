package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"aira/internal/core"
	"aira/internal/runner"
)

// verdictMeaning maps verdict codes a successful reply may carry in place of OK.
var verdictMeaning = map[string]string{
	"PASS":        "the result is a pass",
	"FAIL":        "the result is a fail",
	"UNEVALUATED": "the daemon could not establish a result, so it is not a pass",
}

func appliedResult(response core.Response, data json.RawMessage) paletteResult {
	head := "APPLIED: the daemon accepted the request."
	if meaning, ok := verdictMeaning[response.Code]; ok {
		var fields map[string]json.RawMessage
		if response.Code == "UNEVALUATED" && json.Unmarshal(data, &fields) == nil && strings.EqualFold(replyString(fields, "verdict"), "fail") {
			meaning = "the result is a fail, and the daemon could not establish the rest"
		}
		head = "VERDICT " + response.Code + ": " + meaning + "."
	}
	return paletteResult{Outcome: paletteApplied, Data: data, Text: replyText(head, data, response.Warnings), Details: rawReply(response)}
}

func rejectedResult(response core.Response, data json.RawMessage) paletteResult {
	return paletteResult{Outcome: paletteRejected, Text: replyText("REJECTED: the daemon refused the request.\n"+replyError(response), data, response.Warnings), Details: rawReply(response)}
}

func unconfirmedResult(response core.Response, data json.RawMessage) paletteResult {
	return paletteResult{Outcome: paletteOutcomeUnknown, Text: replyText("UNEVALUATED — outcome unknown\n"+replyError(response), data, response.Warnings), Details: rawReply(response)}
}

func replyError(response core.Response) string {
	message := strings.TrimSpace(response.Error)
	if !strings.HasPrefix(message, response.Code) {
		message = strings.TrimSpace(response.Code + ": " + message)
	}
	return message
}

func replyText(head string, data json.RawMessage, warnings []string) string {
	lines := []string{head}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) == nil {
		if name := replyString(fields, "name"); name != "" {
			if owner := replyString(fields, "owner"); owner != "" {
				name += " (owner " + owner + ")"
			}
			lines = append(lines, "Name: "+name)
		}
		for _, key := range []string{"id", "status", "phase", "code", "message", "reason", "error", "hint"} {
			if value := replyString(fields, key); value != "" {
				lines = append(lines, strings.ToUpper(key[:1])+key[1:]+": "+value)
			}
		}
		if session := replyString(fields, "session"); session != "" {
			if previous, tier := replyString(fields, "previous"), replyString(fields, "tier"); previous != "" && tier != "" {
				lines = append(lines, "session "+session+": "+previous+" -> "+tier)
			}
		}
		var before, after *int64
		if json.Unmarshal(fields["old_reserve_bytes"], &before) == nil && json.Unmarshal(fields["new_reserve_bytes"], &after) == nil && before != nil && after != nil {
			lines = append(lines, "Reserve: "+runner.FormatConfineMegabytes(*before)+" → "+runner.FormatConfineMegabytes(*after))
		}
		lines = append(lines, replyEntries(fields)...)
	}
	for _, warning := range warnings {
		lines = append(lines, "Warning: "+warning)
	}
	return strings.Join(lines, "\n")
}

const replyEntryLimit = 5

func replyEntries(fields map[string]json.RawMessage) []string {
	var reasons, passes []string
	for _, list := range []string{"findings", "unevaluated_findings", "warnings"} {
		var entries []map[string]json.RawMessage
		if json.Unmarshal(replyField(fields, list), &entries) != nil {
			continue
		}
		for _, entry := range entries {
			line := replyEntry(entry)
			if list == "warnings" && line != "" {
				line = "warning: " + line
			}
			switch {
			case line == "":
			case strings.EqualFold(replyString(entry, "verdict"), "pass"):
				passes = append(passes, "• "+line)
			default:
				reasons = append(reasons, "• "+line)
			}
		}
	}
	all := append(reasons, passes...)
	if len(all) <= replyEntryLimit {
		return all
	}
	return append(all[:replyEntryLimit:replyEntryLimit], fmt.Sprintf("• … and %d more (d shows them)", len(all)-replyEntryLimit))
}

func replyEntry(entry map[string]json.RawMessage) string {
	var parts []string
	for _, key := range []string{"verdict", "code", "message"} {
		if value := replyString(entry, key); value != "" {
			parts = append(parts, value)
		}
	}
	line := strings.Join(parts, " ")
	if about := replyString(entry, "subject"); about != "" && line != "" {
		return about + ": " + line
	}
	return line
}

func replyField(fields map[string]json.RawMessage, key string) json.RawMessage {
	for name, raw := range fields {
		if strings.EqualFold(name, key) {
			return raw
		}
	}
	return nil
}

func replyString(fields map[string]json.RawMessage, key string) string {
	var value string
	if json.Unmarshal(replyField(fields, key), &value) != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

func rawReply(response core.Response) string {
	raw, err := json.MarshalIndent(response, "", "  ")
	if err != nil {
		return ""
	}
	return string(raw)
}
