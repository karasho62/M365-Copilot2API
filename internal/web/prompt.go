package web

import (
	"fmt"
	"m365-copilot2api/internal/chathub"
	"regexp"
	"strings"
)

var (
	systemReminderOpenTagPattern    = regexp.MustCompile(`(?i)<system[-_]reminder\b[^>]*>`)
	systemReminderCloseTagPattern   = regexp.MustCompile(`(?i)</system[-_]reminder\s*>`)
	deferredToolsReminderTagPattern = regexp.MustCompile(`(?is)<system[-_]reminder\b[^>]*>\s*(IMPORTANT:\s*There are additional deferred tools.*?)\s*</system[-_]reminder\s*>`)
	deferredToolsContextNotePattern = regexp.MustCompile(`(?is)Context note:\s*\r?\n\s*(IMPORTANT:\s*There are additional deferred tools.*?)(?:\r?\n\s*\r?\n|$)`)
)

const continuationToolAnchor = "Continue the active user request from earlier in this conversation using the latest tool results below."

// neutralizeSystemReminderTags replaces <system_reminder> / <system-reminder>
// XML wrapper tags injected by IDE clients (VS Code Copilot Chat, Claude Code)
// with plain-text markers so Microsoft 365's JailBreakClassifier does not
// flag legitimate IDE context inside user turns, while preserving inner content.
func neutralizeSystemReminderTags(text string) string {
	if !strings.Contains(strings.ToLower(text), "system") {
		return text
	}
	text = systemReminderOpenTagPattern.ReplaceAllString(text, "Context note:\n")
	text = systemReminderCloseTagPattern.ReplaceAllString(text, "")
	return text
}

func flattenPromptMessagesBudgeted(messages []oaiMsg, attachments []chathub.Attachment, budget int) (string, []chathub.Attachment, bool, error) {
	truncatedMsgs, truncated, err := slidingWindow(messages, budget)
	if err != nil {
		return "", attachments, false, err
	}
	prompt, atts := flattenPromptMessages(truncatedMsgs, attachments)
	return prompt, atts, truncated, nil
}

// flattenAtoms delegates to context_budget flattenAtoms for atom-aware flattening.
func flattenAtomsAlias(atoms []contextAtom, attachments []chathub.Attachment) (string, []chathub.Attachment) {
	return flattenAtoms(atoms, attachments)
}

func currentUserTaskPrompt(messages []oaiMsg, fallback string) string {
	active := activeMessages(messages)
	current := make([]oaiMsg, 0, len(messages))
	for _, message := range messages {
		switch strings.ToLower(strings.TrimSpace(message.Role)) {
		case "system", "developer":
			current = append(current, message)
		}
	}
	for _, message := range active {
		if strings.EqualFold(strings.TrimSpace(message.Role), "user") {
			current = append(current, message)
		}
	}
	prompt, _ := flattenPromptMessages(current, nil)
	if strings.TrimSpace(prompt) == "" {
		return fallback
	}
	return prompt
}

// currentUserTaskPromptOnly returns only the active turn's user messages
// without re-emitting [system]/[developer] instructions. Used when continuing
// an already-established server-side M365 conversation that already received
// the system prompt on Turn 1.
func currentUserTaskPromptOnly(messages []oaiMsg, fallback string) string {
	active := activeMessages(messages)
	current := make([]oaiMsg, 0, len(active))
	for _, message := range active {
		if strings.EqualFold(strings.TrimSpace(message.Role), "user") {
			current = append(current, message)
		}
	}
	prompt, _ := flattenPromptMessages(current, nil)
	if strings.TrimSpace(prompt) == "" {
		return fallback
	}
	return prompt
}

func normalizeDeferredToolsNotice(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func collectDeferredToolsNotices(messages []oaiMsg) map[string]bool {
	notices := map[string]bool{}
	for _, m := range messages {
		txt, _ := parseContent(m.Content)
		if !strings.Contains(strings.ToLower(txt), "deferred tools") {
			continue
		}
		for _, match := range deferredToolsReminderTagPattern.FindAllStringSubmatch(txt, -1) {
			if len(match) > 1 {
				if norm := normalizeDeferredToolsNotice(match[1]); norm != "" {
					notices[norm] = true
				}
			}
		}
		neutralized := neutralizeSystemReminderTags(txt)
		for _, match := range deferredToolsContextNotePattern.FindAllStringSubmatch(neutralized, -1) {
			if len(match) > 1 {
				if norm := normalizeDeferredToolsNotice(match[1]); norm != "" {
					notices[norm] = true
				}
			}
		}
	}
	return notices
}

func stripDuplicateDeferredToolsFromString(text string, priorNotices map[string]bool) string {
	if len(priorNotices) == 0 || !strings.Contains(strings.ToLower(text), "deferred tools") {
		return text
	}
	out := deferredToolsReminderTagPattern.ReplaceAllStringFunc(text, func(full string) string {
		sub := deferredToolsReminderTagPattern.FindStringSubmatch(full)
		if len(sub) > 1 && priorNotices[normalizeDeferredToolsNotice(sub[1])] {
			return ""
		}
		return full
	})
	out = deferredToolsContextNotePattern.ReplaceAllStringFunc(out, func(full string) string {
		sub := deferredToolsContextNotePattern.FindStringSubmatch(full)
		if len(sub) > 1 && priorNotices[normalizeDeferredToolsNotice(sub[1])] {
			return ""
		}
		return full
	})
	return strings.TrimSpace(out)
}

func stripDuplicateDeferredToolsFromMessage(m oaiMsg, priorNotices map[string]bool) oaiMsg {
	if len(priorNotices) == 0 {
		return m
	}
	switch v := m.Content.(type) {
	case string:
		m.Content = stripDuplicateDeferredToolsFromString(v, priorNotices)
	case []any:
		parts := make([]any, 0, len(v))
		for _, item := range v {
			mp, ok := item.(map[string]any)
			if !ok {
				parts = append(parts, item)
				continue
			}
			if txt, ok := mp["text"].(string); ok {
				cleaned := stripDuplicateDeferredToolsFromString(txt, priorNotices)
				if cleaned == "" && strings.EqualFold(fmt.Sprint(mp["type"]), "text") {
					continue
				}
				cp := make(map[string]any, len(mp))
				for k, val := range mp {
					cp[k] = val
				}
				cp["text"] = cleaned
				parts = append(parts, cp)
				continue
			}
			parts = append(parts, item)
		}
		m.Content = parts
	}
	return m
}

// continuationTurnPrompt builds the slimmed user-task prompt for a turn inside
// an already-established server-side M365 conversation.
//
// When hasCompletedTools is true, it preserves only mid-turn user steering
// messages appearing strictly after the last assistant/tool message, or emits a
// compact 1-line continuation anchor otherwise. When hasCompletedTools is false,
// it delegates to currentUserTaskPromptOnly while stripping deferred-tools
// reminder blocks that already appeared identically in priorHistory.
func continuationTurnPrompt(messages []oaiMsg, hasCompletedTools bool, priorHistory []oaiMsg, fallback string) string {
	if hasCompletedTools {
		lastAgentIdx := -1
		for i := len(messages) - 1; i >= 0; i-- {
			role := strings.ToLower(strings.TrimSpace(messages[i].Role))
			if role == "assistant" || role == "tool" {
				lastAgentIdx = i
				break
			}
		}
		var steering []oaiMsg
		if lastAgentIdx >= 0 {
			for _, m := range messages[lastAgentIdx+1:] {
				if isUserMessageRole(m.Role) {
					steering = append(steering, m)
				}
			}
		}
		if len(steering) > 0 {
			prompt, _ := flattenPromptMessages(steering, nil)
			if strings.TrimSpace(prompt) != "" {
				return prompt
			}
		}
		return continuationToolAnchor
	}

	priorNotices := collectDeferredToolsNotices(priorHistory)
	if len(priorNotices) == 0 {
		return currentUserTaskPromptOnly(messages, fallback)
	}
	active := activeMessages(messages)
	current := make([]oaiMsg, 0, len(active))
	for _, message := range active {
		if strings.EqualFold(strings.TrimSpace(message.Role), "user") {
			current = append(current, stripDuplicateDeferredToolsFromMessage(message, priorNotices))
		}
	}
	prompt, _ := flattenPromptMessages(current, nil)
	if strings.TrimSpace(prompt) == "" {
		return fallback
	}
	return prompt
}

func flattenPromptMessages(messages []oaiMsg, attachments []chathub.Attachment) (string, []chathub.Attachment) {
	var systemParts []string
	var rest []oaiMsg
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			txt, sysFiles := parseContent(m.Content)
			attachments = append(attachments, sysFiles...)
			txt = strings.TrimSpace(txt)
			if txt != "" {
				systemParts = append(systemParts, txt)
			}
		} else {
			rest = append(rest, m)
		}
	}
	var b strings.Builder
	if len(systemParts) > 0 {
		b.WriteString("\n[system]\n")
		b.WriteString(strings.Join(systemParts, "\n"))
		b.WriteString("\n")
	}
	for _, m := range rest {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "" {
			role = "user"
		}
		content := m.Content
		if role == "tool" {
			switch v := content.(type) {
			case nil:
				content = ""
			case string:
			default:
				content = mustJSON(v)
			}
		}
		txt, files := parseContent(content)
		attachments = append(attachments, files...)
		txt = strings.TrimSpace(neutralizeSystemReminderTags(txt))
		if len(m.ToolCalls) > 0 {
			if txt != "" {
				b.WriteString(fmt.Sprintf("\n[%s]\n%s\n", role, txt))
			}
			b.WriteString(fmt.Sprintf("\n[%s tool_calls]\n%s\n", role, mustJSON(m.ToolCalls)))
			continue
		}
		if role == "tool" {
			txt = compactToolResult(txt, 4000)
			b.WriteString(fmt.Sprintf("\n[tool result id=%s]\n%s\n", m.ToolCallID, txt))
			continue
		}
		if txt == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("\n[%s]\n%s\n", role, txt))
	}
	return strings.TrimSpace(b.String()), attachments
}
