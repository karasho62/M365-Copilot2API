package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func realisticVSCodeTools30() []map[string]any {
	tools := make([]map[string]any, 0, 30)

	// Large nested ask_user schema similar to VS Code Copilot Chat.
	tools = append(tools, map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "ask_user",
			"description": "Ask the user one or more structured questions with optional choices, multi-select, free-form input, and default recommendations before proceeding with ambiguous implementation decisions or destructive changes.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"questions": map[string]any{
						"type":        "array",
						"description": "Ordered list of structured questions to present interactively to the user.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":          map[string]any{"type": "string", "description": "Stable identifier for correlating the user answer with the question."},
								"question":    map[string]any{"type": "string", "description": "Clear concise question prompt shown to the user."},
								"header":      map[string]any{"type": "string", "description": "Short tab or card header label (max 12 characters)."},
								"multiSelect": map[string]any{"type": "boolean", "description": "Allow selecting multiple options simultaneously."},
								"allowFreeformInput": map[string]any{
									"type":        "boolean",
									"description": "Allow entering a custom answer outside the listed choices.",
								},
								"options": map[string]any{
									"type":        "array",
									"description": "Candidate options presented for quick selection.",
									"items": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"label":       map[string]any{"type": "string", "description": "Display label for the option."},
											"description": map[string]any{"type": "string", "description": "Supporting explanation of the trade-offs of this option."},
											"recommended": map[string]any{"type": "boolean", "description": "Mark this option as the recommended default."},
										},
										"required": []any{"label"},
									},
								},
							},
							"required": []any{"id", "question"},
						},
					},
					"timeoutSeconds": map[string]any{"type": "integer", "description": "Optional timeout before returning control to the caller."},
				},
				"required": []any{"questions"},
			},
		},
	})

	names := []string{
		"read_file", "grep_search", "file_search", "list_dir", "replace_string_in_file",
		"multi_replace_string_in_file", "create_file", "run_in_terminal", "get_terminal_output",
		"get_errors", "get_changed_files", "semantic_search", "list_code_usages", "rename_symbol",
		"find_test_files", "run_tests", "fetch_webpage", "open_simple_browser", "tool_search",
		"manage_todo_list", "create_directory", "delete_file", "move_file", "search_symbols",
		"get_vscode_api", "install_extension", "run_task", "get_task_output", "create_new_jupyter_notebook",
	}
	for _, name := range names {
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": fmt.Sprintf("Execute %s in the active VS Code workspace with full validation, structured diagnostics, and deterministic output formatting for agentic coding workflows.", name),
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":       map[string]any{"type": "string", "description": "Workspace-relative or absolute target path."},
						"query":      map[string]any{"type": "string", "description": "Search pattern or command expression to evaluate."},
						"startLine":  map[string]any{"type": "integer", "description": "Optional 1-based inclusive start line."},
						"endLine":    map[string]any{"type": "integer", "description": "Optional 1-based inclusive end line."},
						"include":    map[string]any{"type": "string", "description": "Optional glob filter limiting inspected files."},
						"maxResults": map[string]any{"type": "integer", "description": "Maximum number of results returned in this call."},
					},
					"required": []any{"path"},
				},
			},
		})
	}
	return tools
}

func realisticLedger20() (agentLedger, map[string]bool) {
	completed := make([]toolEvidence, 0, 20)
	sent := make(map[string]bool, 18)
	for i := 1; i <= 20; i++ {
		id := fmt.Sprintf("call_%02d_abc123def456", i)
		res := fmt.Sprintf("Output for call %d: %s", i, strings.Repeat("line content ok; ", 120))
		if i > 18 {
			res = fmt.Sprintf("FRESH_RESULT_%d: unique diagnostic payload for latest round %s", i, strings.Repeat("detail ", 30))
		}
		completed = append(completed, toolEvidence{
			ID:        id,
			Name:      fmt.Sprintf("read_file_%02d", i),
			Arguments: fmt.Sprintf(`{"path":"internal/web/file_%02d.go"}`, i),
			Result:    res,
		})
		if i <= 18 {
			sent[id] = true
		}
	}
	return agentLedger{Completed: completed, ToolRounds: 20}, sent
}

func TestContinuationSlimmingRound1VsRound2Reduction(t *testing.T) {
	tools := realisticVSCodeTools30()
	ledger, sentCallIDs := realisticLedger20()
	sentHashes := toolSchemaHashes(tools)

	if len(tools) != 30 {
		t.Fatalf("expected 30 tools, got %d", len(tools))
	}
	if len(sentHashes) != 30 {
		t.Fatalf("expected 30 schema hashes, got %d", len(sentHashes))
	}
	for name, h := range sentHashes {
		if len(h) != 16 {
			t.Fatalf("expected 16-hex-char hash for %s, got %q (len %d)", name, h, len(h))
		}
	}

	userReq := "Investigate the continuation prompt bloat across internal/web and summarize the top findings."
	deferredNote := "<system_reminder>IMPORTANT: There are additional deferred tools available via tool_search:\n" +
		strings.Repeat("- mcp_server_tool_example_description_item\n", 20) +
		"</system_reminder>"
	round1Msgs := []oaiMsg{
		{Role: "system", Content: strings.Repeat("You are an expert software engineering assistant. ", 30)},
		{Role: "user", Content: deferredNote + "\n\n" + userReq},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "call_01_abc123def456", "function": map[string]any{"name": "read_file_01", "arguments": `{}`}}}},
		{Role: "tool", ToolCallID: "call_01_abc123def456", Content: "ok"},
	}

	// Round 1 (full prompt + full ledger + full 30 tool schemas).
	fullTask := currentUserTaskPrompt(round1Msgs, "")
	fullLedger := ledger.RouterContext()
	fullPrompt := modelToolStreamPrompt(fullTask+"\n\n"+fullLedger, tools, "auto")

	// Round 2 (delta prompt + delta ledger + cached 30 tool names).
	deltaTask := continuationTurnPrompt(round1Msgs, true, round1Msgs, "")
	deltaLedger, cachedCalls, newCalls := ledger.RouterContextDelta(sentCallIDs)
	deltaPrompt, usedDelta, cachedTools, newTools := modelToolStreamPromptWithState(deltaTask+"\n\n"+deltaLedger, tools, "auto", sentHashes)

	if !usedDelta {
		t.Fatalf("expected usedDelta=true")
	}
	if cachedTools != 30 || newTools != 0 {
		t.Fatalf("expected cachedTools=30 newTools=0, got %d/%d", cachedTools, newTools)
	}
	if cachedCalls != 18 || newCalls != 2 {
		t.Fatalf("expected cachedCalls=18 newCalls=2, got %d/%d", cachedCalls, newCalls)
	}

	reduction := 1.0 - float64(len(deltaPrompt))/float64(len(fullPrompt))
	t.Logf("Round 1 bytes=%d, Round 2 bytes=%d, reduction=%.1f%%", len(fullPrompt), len(deltaPrompt), reduction*100)
	if reduction < 0.80 {
		t.Fatalf("expected >=80%% byte reduction, got %.1f%% (full=%d, delta=%d)", reduction*100, len(fullPrompt), len(deltaPrompt))
	}

	// Every prior call ID must remain present for dedup.
	for i := 1; i <= 18; i++ {
		id := fmt.Sprintf("call_%02d_abc123def456", i)
		if !strings.Contains(deltaLedger, id) {
			t.Fatalf("missing prior call ID %s in delta ledger", id)
		}
	}
	// Both new call outputs must be preserved in full.
	for i := 19; i <= 20; i++ {
		want := ledger.Completed[i-1].Result
		if !strings.Contains(deltaLedger, want) {
			t.Fatalf("missing full output for fresh call %d in delta ledger", i)
		}
	}
	// Critical continuation prompt rules must be present.
	for _, needle := range []string{
		"Previously declared tools",
		"CALL_TOOL:",
		`{"calls":[`,
		"NO markdown", // checked case-insensitively below
		"upstream sandbox",
		"NEW_EVIDENCE_LEDGER:",
	} {
		if !strings.Contains(strings.ToLower(deltaPrompt), strings.ToLower(needle)) {
			t.Fatalf("deltaPrompt missing required instruction %q", needle)
		}
	}
	if strings.Contains(deltaPrompt, "Newly available tools") {
		t.Fatalf("unexpected Newly available tools section when no tools are new")
	}
}

func TestCompactContinuationToolDefsDynamicAdd(t *testing.T) {
	base := realisticVSCodeTools30()
	sentHashes := toolSchemaHashes(base)

	expanded := append([]map[string]any(nil), base...)
	expanded = append(expanded,
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "mcp_new_alpha",
				"description": "Dynamically loaded tool alpha.",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{"alphaArg": map[string]any{"type": "string"}}},
			},
		},
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "mcp_new_beta",
				"description": "Dynamically loaded tool beta.",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{"betaArg": map[string]any{"type": "integer"}}},
			},
		},
	)

	cachedNames, newToolsJSON, currentHashes := compactContinuationToolDefs(expanded, sentHashes)
	if len(cachedNames) != 30 {
		t.Fatalf("expected 30 cached names, got %d", len(cachedNames))
	}
	if len(currentHashes) != 32 {
		t.Fatalf("expected 32 current hashes, got %d", len(currentHashes))
	}

	var decoded []map[string]any
	if err := json.Unmarshal(newToolsJSON, &decoded); err != nil {
		t.Fatalf("failed to unmarshal newToolsJSON: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("expected exactly 2 new tool schemas, got %d", len(decoded))
	}
	gotNames := []string{toolDefName(decoded[0]), toolDefName(decoded[1])}
	if gotNames[0] != "mcp_new_alpha" || gotNames[1] != "mcp_new_beta" {
		t.Fatalf("unexpected new tool names: %v", gotNames)
	}

	prompt, usedDelta, cachedCount, newCount := modelToolStreamPromptWithState("continue", expanded, "auto", sentHashes)
	if !usedDelta || cachedCount != 30 || newCount != 2 {
		t.Fatalf("unexpected stream prompt state: usedDelta=%v cached=%d new=%d", usedDelta, cachedCount, newCount)
	}
	if !strings.Contains(prompt, "Newly available tools (full schemas):") {
		t.Fatalf("expected Newly available tools section")
	}
	if !strings.Contains(prompt, "alphaArg") || !strings.Contains(prompt, "betaArg") {
		t.Fatalf("expected new tool schema parameters in prompt")
	}
	if strings.Contains(prompt, "allowFreeformInput") {
		t.Fatalf("cached ask_user schema should not be re-emitted")
	}
}

func TestCompactContinuationToolDefsDetectsModifiedSchema(t *testing.T) {
	base := realisticVSCodeTools30()
	sentHashes := toolSchemaHashes(base)

	modified := make([]map[string]any, len(base))
	copy(modified, base)
	// Replace read_file with a modified parameter schema.
	modified[1] = map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "read_file",
			"description": "Execute read_file with added encoding parameter.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":     map[string]any{"type": "string"},
					"encoding": map[string]any{"type": "string", "description": "Character encoding override."},
				},
				"required": []any{"path"},
			},
		},
	}

	cachedNames, newToolsJSON, currentHashes := compactContinuationToolDefs(modified, sentHashes)
	if len(cachedNames) != 29 {
		t.Fatalf("expected 29 cached names, got %d", len(cachedNames))
	}
	if currentHashes["read_file"] == sentHashes["read_file"] {
		t.Fatalf("expected read_file hash to change after schema modification")
	}
	var decoded []map[string]any
	if err := json.Unmarshal(newToolsJSON, &decoded); err != nil {
		t.Fatalf("unmarshal newToolsJSON: %v", err)
	}
	if len(decoded) != 1 || toolDefName(decoded[0]) != "read_file" {
		t.Fatalf("expected only modified read_file schema to be re-emitted, got %v", decoded)
	}
	if !strings.Contains(string(newToolsJSON), "encoding") {
		t.Fatalf("expected new encoding parameter in re-emitted schema")
	}
}

func TestContinuationTurnPromptCases(t *testing.T) {
	deferredBody := "IMPORTANT: There are additional deferred tools available via tool_search:\n- tool_a\n- tool_b"
	taggedDeferred := "<system_reminder>\n" + deferredBody + "\n</system_reminder>"
	neutralDeferred := "Context note:\n" + deferredBody

	// 1. Normal tool continuation -> compact 1-line anchor.
	normalMsgs := []oaiMsg{
		{Role: "system", Content: "System instructions"},
		{Role: "user", Content: taggedDeferred + "\n\nFix the bug in router.go"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "call_1", "function": map[string]any{"name": "read_file", "arguments": `{}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: "file contents"},
	}
	got := continuationTurnPrompt(normalMsgs, true, normalMsgs[:2], "fallback")
	wantAnchor := "Continue the active user request from earlier in this conversation using the latest tool results below."
	if got != wantAnchor {
		t.Fatalf("normal continuation = %q, want %q", got, wantAnchor)
	}

	// 2. Mid-turn user steering strictly after last assistant/tool message.
	steeringMsgs := append(append([]oaiMsg(nil), normalMsgs...), oaiMsg{
		Role:    "user",
		Content: "Actually focus only on router_stream.go instead.",
	})
	gotSteering := continuationTurnPrompt(steeringMsgs, true, normalMsgs[:2], "fallback")
	if !strings.Contains(gotSteering, "Actually focus only on router_stream.go instead.") {
		t.Fatalf("expected steering message to be preserved, got %q", gotSteering)
	}
	if strings.Contains(gotSteering, "Fix the bug in router.go") {
		t.Fatalf("old user request should not be re-emitted with mid-turn steering, got %q", gotSteering)
	}

	// 3. Turn 2 brand-new user message strips identical deferred-tools reminder (tagged).
	priorHistory := []oaiMsg{
		{Role: "user", Content: taggedDeferred + "\n\nTurn 1 task"},
		{Role: "assistant", Content: "Done with Turn 1."},
	}
	turn2Msgs := append(append([]oaiMsg(nil), priorHistory...), oaiMsg{
		Role:    "user",
		Content: taggedDeferred + "\n\nTurn 2 task: run unit tests",
	})
	gotTurn2 := continuationTurnPrompt(turn2Msgs, false, priorHistory, "fallback")
	if strings.Contains(gotTurn2, "additional deferred tools") {
		t.Fatalf("expected duplicate tagged deferred-tools reminder to be stripped, got %q", gotTurn2)
	}
	if !strings.Contains(gotTurn2, "Turn 2 task: run unit tests") {
		t.Fatalf("expected Turn 2 user prompt intact, got %q", gotTurn2)
	}

	// 4. Turn 2 strips identical neutralized Context note deferred-tools reminder.
	turn2Neutral := append(append([]oaiMsg(nil), priorHistory...), oaiMsg{
		Role:    "user",
		Content: neutralDeferred + "\n\nTurn 2 neutralized task",
	})
	gotNeutral := continuationTurnPrompt(turn2Neutral, false, priorHistory, "fallback")
	if strings.Contains(gotNeutral, "additional deferred tools") {
		t.Fatalf("expected duplicate neutralized deferred-tools reminder to be stripped, got %q", gotNeutral)
	}
	if !strings.Contains(gotNeutral, "Turn 2 neutralized task") {
		t.Fatalf("expected Turn 2 neutralized prompt intact, got %q", gotNeutral)
	}

	// 5. Changed deferred-tools reminder MUST be kept.
	changedDeferred := "<system_reminder>\n" + deferredBody + "\n- tool_c\n</system_reminder>"
	turn2Changed := append(append([]oaiMsg(nil), priorHistory...), oaiMsg{
		Role:    "user",
		Content: changedDeferred + "\n\nTurn 2 changed tools task",
	})
	gotChanged := continuationTurnPrompt(turn2Changed, false, priorHistory, "fallback")
	if !strings.Contains(gotChanged, "tool_c") {
		t.Fatalf("expected modified deferred-tools reminder to be preserved, got %q", gotChanged)
	}
	if !strings.Contains(gotChanged, "Turn 2 changed tools task") {
		t.Fatalf("expected Turn 2 changed task intact, got %q", gotChanged)
	}
}

func TestContinuationHelpersEmptyStateFallbacks(t *testing.T) {
	tools := realisticVSCodeTools30()
	ledger, _ := realisticLedger20()

	// Empty sentToolHashes -> exact fallback to modelToolStreamPrompt.
	wantPrompt := modelToolStreamPrompt("hello", tools, "auto")
	gotPrompt, usedDelta, cachedCount, newCount := modelToolStreamPromptWithState("hello", tools, "auto", nil)
	if usedDelta || cachedCount != 0 || newCount != len(tools) {
		t.Fatalf("unexpected fallback metadata: usedDelta=%v cached=%d new=%d", usedDelta, cachedCount, newCount)
	}
	if gotPrompt != wantPrompt {
		t.Fatalf("expected exact fallback to modelToolStreamPrompt")
	}

	// Non-empty sentToolHashes with no matching names -> exact fallback.
	gotUnmatched, usedDelta, cachedCount, newCount := modelToolStreamPromptWithState("hello", tools, "auto", map[string]string{"nonexistent": "0123456789abcdef"})
	if usedDelta || cachedCount != 0 || newCount != len(tools) || gotUnmatched != wantPrompt {
		t.Fatalf("expected fallback when no tool hashes match")
	}

	// Empty sentCallIDs -> exact fallback to RouterContext.
	wantLedger := ledger.RouterContext()
	gotLedger, cachedCalls, newCalls := ledger.RouterContextDelta(nil)
	if cachedCalls != 0 || newCalls != len(ledger.Completed) || gotLedger != wantLedger {
		t.Fatalf("expected exact fallback to RouterContext when sentCallIDs is empty")
	}

	// Unmatched sentCallIDs -> exact fallback to RouterContext.
	gotUnmatchedLedger, cachedCalls, newCalls := ledger.RouterContextDelta(map[string]bool{"call_missing": true})
	if cachedCalls != 0 || newCalls != len(ledger.Completed) || gotUnmatchedLedger != wantLedger {
		t.Fatalf("expected exact fallback to RouterContext when no call IDs match")
	}
}

func TestRouterContextDeltaRepeatedFailureAndBudgetStepDown(t *testing.T) {
	sent := map[string]bool{"call_01": true}
	completed := []toolEvidence{
		{ID: "call_01", Name: "run_tests", Arguments: `{"path":"."}`, Result: "ok"},
	}
	// Add 10 huge fresh results to force budget step-down.
	for i := 2; i <= 11; i++ {
		completed = append(completed, toolEvidence{
			ID:        fmt.Sprintf("call_%02d", i),
			Name:      "read_file",
			Arguments: fmt.Sprintf(`{"path":"f%d.go"}`, i),
			Result:    fmt.Sprintf("MARKER_%02d_%s", i, strings.Repeat("x", 3800)),
			Failed:    i >= 9,
		})
	}
	l := agentLedger{
		Completed:       completed,
		RepeatedCall:    true,
		RepeatedFailure: true,
	}
	text, cachedCount, newCount := l.RouterContextDelta(sent)
	if cachedCount != 1 || newCount != 10 {
		t.Fatalf("expected 1 cached and 10 new, got %d/%d", cachedCount, newCount)
	}
	if !strings.Contains(text, "change strategy instead of retrying unchanged") {
		t.Fatalf("expected repeated-failure guidance in delta context")
	}
	if !strings.Contains(text, "call_01:run_tests") {
		t.Fatalf("expected cached call summary in delta context")
	}
	if !strings.Contains(text, "MARKER_11_") {
		t.Fatalf("expected latest fresh result marker to be preserved after budget step-down")
	}
	if len(text) > maxDeltaRouterContextBytes+1024 {
		t.Fatalf("expected delta context to stay bounded near %d bytes, got %d", maxDeltaRouterContextBytes, len(text))
	}
}
