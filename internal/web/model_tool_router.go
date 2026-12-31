package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	compactToolDescMaxRunes = 220
	compactPropDescMaxRunes = 100
)

func compactDescription(raw string, maxRunes int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if s == "" || maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "..."
}

func compactSchemaNode(node any) any {
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			switch k {
			case "description":
				if s, ok := val.(string); ok {
					out[k] = compactDescription(s, compactPropDescMaxRunes)
				} else {
					out[k] = val
				}
			case "properties":
				if props, ok := val.(map[string]any); ok {
					cp := make(map[string]any, len(props))
					for pk, pv := range props {
						cp[pk] = compactSchemaNode(pv)
					}
					out[k] = cp
				} else {
					out[k] = val
				}
			case "items", "additionalProperties":
				out[k] = compactSchemaNode(val)
			case "anyOf", "oneOf", "allOf":
				if arr, ok := val.([]any); ok {
					ca := make([]any, len(arr))
					for i, item := range arr {
						ca[i] = compactSchemaNode(item)
					}
					out[k] = ca
				} else {
					out[k] = val
				}
			default:
				out[k] = val
			}
		}
		return out
	default:
		return node
	}
}

func toolDefName(tool map[string]any) string {
	fn, ok := tool["function"].(map[string]any)
	if !ok {
		return ""
	}
	name, _ := fn["name"].(string)
	return strings.TrimSpace(name)
}

// compactToolDef trims verbose multi-paragraph prose descriptions in a single
// tool schema while preserving 100% of tool name, parameter names, types,
// enums, and required fields.
func compactToolDef(tool map[string]any) map[string]any {
	fn, ok := tool["function"].(map[string]any)
	if !ok {
		return tool
	}
	fnCopy := make(map[string]any, len(fn))
	for k, v := range fn {
		switch k {
		case "description":
			if s, ok := v.(string); ok {
				fnCopy[k] = compactDescription(s, compactToolDescMaxRunes)
			} else {
				fnCopy[k] = v
			}
		case "parameters":
			fnCopy[k] = compactSchemaNode(v)
		default:
			fnCopy[k] = v
		}
	}
	tCopy := make(map[string]any, len(tool))
	for k, v := range tool {
		tCopy[k] = v
	}
	tCopy["function"] = fnCopy
	return tCopy
}

// toolSchemaHashes maps each tool's function name to the first 16 hex chars
// of SHA-256 of its marshaled compactToolDef representation.
func toolSchemaHashes(tools []map[string]any) map[string]string {
	hashes := make(map[string]string, len(tools))
	for _, t := range tools {
		name := toolDefName(t)
		if name == "" {
			continue
		}
		b, err := json.Marshal(compactToolDef(t))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		hashes[name] = hex.EncodeToString(sum[:])[:16]
	}
	return hashes
}

// compactContinuationToolDefs separates tools whose compacted schema hash
// matches sentHashes from new or changed tools whose full compacted schema
// must be emitted.
func compactContinuationToolDefs(tools []map[string]any, sentHashes map[string]string) (cachedNames []string, newToolsJSON []byte, currentHashes map[string]string) {
	currentHashes = toolSchemaHashes(tools)
	var newTools []map[string]any
	for _, t := range tools {
		name := toolDefName(t)
		if name != "" && sentHashes[name] != "" && sentHashes[name] == currentHashes[name] {
			cachedNames = append(cachedNames, name)
			continue
		}
		newTools = append(newTools, compactToolDef(t))
	}
	if len(newTools) > 0 {
		newToolsJSON, _ = json.Marshal(newTools)
	}
	return cachedNames, newToolsJSON, currentHashes
}

// compactToolDefsJSON trims verbose multi-paragraph prose descriptions in tool
// schemas while preserving 100% of tool names, parameter names, types, enums,
// and required fields for accurate router/inline schema validation.
func compactToolDefsJSON(tools []map[string]any) []byte {
	compact := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		compact = append(compact, compactToolDef(t))
	}
	b, _ := json.Marshal(compact)
	return b
}

func modelToolRouterPrompt(prompt string, tools []map[string]any, choice any) string {
	return modelToolRouterPromptWithWorkIQ(prompt, tools, choice, false)
}

func modelToolRouterPromptWithWorkIQ(prompt string, tools []map[string]any, choice any, workIQ bool) string {
	defs := compactToolDefsJSON(tools)
	mode := normalizedToolChoiceMode(choice)
	rules := `- If a single tool is needed, respond with: CALL_TOOL: tool_name({"arg1":"value1"})
- If multiple independent read-only inspections/reads/searches are needed (such as view, read_file, grep, glob, list, tool_search), batch them in ONE response using JSON: {"calls":[{"name":"tool1","arguments":{...}},{"name":"tool2","arguments":{...}}]} (up to 8 read-only calls)
- Keep mutating or shell actions (edit, create, write, delete, powershell, bash) to a single call per turn
- If no tool is needed, respond with: NO_TOOL_NEEDED
- All listed tools are real, active, and callable on the user's local workspace right now (including reading, searching, running commands, and editing local files)
- Never use or describe the upstream code interpreter or sandbox; select only from the available tools above
- Only use tools from the available list above
- Validate all arguments against the tool's schema
- Do not invent tools that are not in the list`
	if workIQ {
		rules += `
- Microsoft 365 organizational data (Outlook emails, Teams chats/channels, Calendar meetings, OneDrive/SharePoint files, people/directory) is searched natively by the upstream assistant without calling Available tools: respond with NO_TOOL_NEEDED unless the request requires local filesystem, shell, editing, or declared client function execution`
	}
	// Multi-turn: completed tool evidence (tool[...], tool_calls:, EVIDENCE_LEDGER:, NEW_EVIDENCE_LEDGER:) was already
	// acted upon, so re-invoking those tools would duplicate work.
	if strings.Contains(prompt, "tool_calls:") || strings.Contains(prompt, "tool[call_") || strings.Contains(prompt, "EVIDENCE_LEDGER:") || strings.Contains(prompt, "NEW_EVIDENCE_LEDGER:") {
		rules += `
- Completed evidence must not be repeated: tool_calls/tool[call_x]/EVIDENCE_LEDGER rows are prior results already delivered to the user, never re-invoke them
- Only start a new tool call when fresh unfinished work remains on the current request`
	}
	return fmt.Sprintf(`You are a tool selection assistant. Based on the user request, decide which tool(s) to call next.

Available tools: %s

MODE: %s

User request and evidence:
%s

Rules (these override the request above):
%s
OUTPUT FORMAT (mandatory, reply with only one of these — no markdown fences, no prose):
- Single tool: CALL_TOOL: tool_name({"arg1":"value1"})
- Multiple independent read-only tools: {"calls":[{"name":"tool1","arguments":{...}},{"name":"tool2","arguments":{...}}]}
- No tool needed: NO_TOOL_NEEDED
Never answer the request itself, never describe a plan, and never use the upstream sandbox.`, defs, mode, prompt, rules)
}

func isNoToolNeededResponse(text string) bool {
	return strings.EqualFold(strings.TrimSpace(text), "NO_TOOL_NEEDED")
}

// extractJSONObjectEnd finds the end offset (exclusive) of a balanced JSON
// object starting at s[0] == '{', respecting JSON strings and escape sequences.
func extractJSONObjectEnd(s string) (int, bool) {
	if len(s) == 0 || s[0] != '{' {
		return 0, false
	}
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}

func parseCallToolLines(text string, tools []map[string]any, choice any) ([]detectedToolCall, bool) {
	lower := strings.ToLower(text)
	const marker = "call_tool:"
	pos := 0
	var out []detectedToolCall
	for pos < len(lower) {
		rel := strings.Index(lower[pos:], marker)
		if rel < 0 {
			break
		}
		start := pos + rel + len(marker)
		rest := text[start:]
		openParen := strings.IndexByte(rest, '(')
		if openParen <= 0 {
			pos = start
			continue
		}
		name := strings.TrimSpace(rest[:openParen])
		afterParen := rest[openParen+1:]
		trimmed := strings.TrimLeft(afterParen, " \t\r\n")
		wsSkipped := len(afterParen) - len(trimmed)
		objEnd, ok := extractJSONObjectEnd(trimmed)
		if !ok {
			pos = start + openParen + 1
			continue
		}
		argsStr := trimmed[:objEnd]
		var args map[string]any
		if json.Unmarshal([]byte(argsStr), &args) == nil && toolChoiceAllows(choice, name) {
			fn := toolFunction(name, tools)
			if fn != nil && schemaValid(args, fn) == nil {
				b, _ := json.Marshal(args)
				out = append(out, detectedToolCall{
					ID:        callID(name, string(b), len(out)),
					Type:      toolType(name, tools),
					Name:      name,
					Arguments: b,
				})
			}
		}
		next := start + openParen + 1 + wsSkipped + objEnd
		if next < len(text) {
			if closeParen := strings.IndexByte(text[next:], ')'); closeParen >= 0 && strings.TrimSpace(text[next:next+closeParen]) == "" {
				next += closeParen + 1
			}
		}
		pos = next
	}
	if len(out) > 0 {
		return out, true
	}
	return nil, false
}

func parseModelToolDecision(text string, tools []map[string]any, choice any) ([]detectedToolCall, bool) {
	text = strings.TrimSpace(text)
	// Try natural-language CALL_TOOL format first (supports single or multi-line).
	if calls, ok := parseCallToolLines(text, tools, choice); ok {
		return calls, true
	}
	if strings.Contains(text, "NO_TOOL_NEEDED") || strings.Contains(text, "no_tool_needed") {
		return nil, true
	}
	// Fallback: try JSON {"calls":[...]} envelope (optionally inside a fence).
	if i := strings.Index(text, "```"); i >= 0 {
		fenced := text[i+3:]
		if nl := strings.IndexByte(fenced, '\n'); nl >= 0 {
			fenced = fenced[nl+1:]
		}
		if endFence := strings.LastIndex(fenced, "```"); endFence >= 0 {
			fenced = fenced[:endFence]
		}
		text = strings.TrimSpace(fenced)
	}
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil, false
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal([]byte(text[start:end+1]), &probe) != nil {
		return nil, false
	}
	if _, ok := probe["calls"]; !ok {
		return nil, false
	}
	var envelope struct {
		Calls []struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"calls"`
	}
	if json.Unmarshal([]byte(text[start:end+1]), &envelope) != nil {
		return nil, false
	}
	out := make([]detectedToolCall, 0, len(envelope.Calls))
	for i, c := range envelope.Calls {
		fn := toolFunction(c.Name, tools)
		if fn == nil || c.Arguments == nil || !toolChoiceAllows(choice, c.Name) || schemaValid(c.Arguments, fn) != nil {
			continue
		}
		b, _ := json.Marshal(c.Arguments)
		out = append(out, detectedToolCall{ID: callID(c.Name, string(b), i), Type: toolType(c.Name, tools), Name: c.Name, Arguments: b})
	}
	return out, true
}
