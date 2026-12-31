package web

import (
	"fmt"
	"strings"
	"testing"
)

func TestCompactToolResultKeepsHeadTailAndError(t *testing.T) {
	s := "start\n" + strings.Repeat("progress line\n", 1000) + "ERROR: build failed\nexit code 1"
	got := compactToolResult(s, 800)
	if len(got) > 900 || !strings.Contains(got, "start") || !strings.Contains(got, "ERROR: build failed") || !strings.Contains(got, "exit code 1") || !strings.Contains(got, "truncated") {
		t.Fatalf("bad compact result: %d %q", len(got), got)
	}
}

func TestAgentLedgerDetectsRepeatedFailure(t *testing.T) {
	msgs := []oaiMsg{
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c1", "type": "function", "function": map[string]any{"name": "run", "arguments": "{\"cmd\":\"build\"}"}}}},
		{Role: "tool", ToolCallID: "c1", Content: "exit code 1: failed"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c2", "type": "function", "function": map[string]any{"name": "run", "arguments": "{\"cmd\":\"build\"}"}}}},
		{Role: "tool", ToolCallID: "c2", Content: "exit code 1: failed"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c3", "type": "function", "function": map[string]any{"name": "run", "arguments": "{\"cmd\":\"build\"}"}}}},
		{Role: "tool", ToolCallID: "c3", Content: "different explicit error"},
	}
	l := buildAgentLedger(msgs)
	if !l.RepeatedFailure {
		t.Fatalf("expected repeated failure: %+v", l)
	}
	if !strings.Contains(l.RouterContext(), "change strategy") {
		t.Fatal(l.RouterContext())
	}
}

func TestAgentLedgerSuccessClearsFailureSequence(t *testing.T) {
	msgs := []oaiMsg{
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c1", "function": map[string]any{"name": "apply_patch", "arguments": "{\"patchText\":\"a\"}"}}}},
		{Role: "tool", ToolCallID: "c1", Content: "error"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c2", "function": map[string]any{"name": "apply_patch", "arguments": "{\"patchText\":\"a\"}"}}}},
		{Role: "tool", ToolCallID: "c2", Content: "failed"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c3", "function": map[string]any{"name": "apply_patch", "arguments": "{\"patchText\":\"a\"}"}}}},
		{Role: "tool", ToolCallID: "c3", Content: "Done"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "c4", "function": map[string]any{"name": "apply_patch", "arguments": "{\"patchText\":\"a\"}"}}}},
		{Role: "tool", ToolCallID: "c4", Content: "error"},
	}
	if l := buildAgentLedger(msgs); l.RepeatedFailure {
		t.Fatalf("success did not clear failure sequence: %+v", l)
	}
}

func TestAgentLedgerDifferentArgumentsDoNotRepeatFailure(t *testing.T) {
	var msgs []oaiMsg
	for i, patch := range []string{"a", "b", "a", "c"} {
		id := fmt.Sprintf("c%d", i)
		args := fmt.Sprintf("{\"patchText\":%q}", patch)
		msgs = append(msgs,
			oaiMsg{Role: "assistant", ToolCalls: []map[string]any{{"id": id, "function": map[string]any{"name": "apply_patch", "arguments": args}}}},
			oaiMsg{Role: "tool", ToolCallID: id, Content: "explicit error"},
		)
	}
	if l := buildAgentLedger(msgs); l.RepeatedFailure {
		t.Fatalf("different arguments were conflated: %+v", l)
	}
}

func TestAgentLedgerEvidenceAndUniqueCallIDs(t *testing.T) {
	a := scopedCallID("run", "{}", 0, "turn-a")
	b := scopedCallID("run", "{}", 0, "turn-b")
	if a == b {
		t.Fatal("call IDs collide across turns")
	}
	l := buildAgentLedger([]oaiMsg{{Role: "assistant", ToolCalls: []map[string]any{{"id": "c1", "type": "function", "function": map[string]any{"name": "create", "arguments": "{}"}}}}, {Role: "tool", ToolCallID: "c1", Content: "created"}})
	if len(l.Completed) != 1 || !strings.Contains(l.RouterContext(), "c1") {
		t.Fatalf("missing evidence: %+v", l)
	}
}

func TestAgentLedgerDetectsRepeatedCallAndRoundLimit(t *testing.T) {
	var msgs []oaiMsg
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs, oaiMsg{Role: "assistant", ToolCalls: []map[string]any{{"id": id, "type": "function", "function": map[string]any{"name": "poll", "arguments": "{\"id\":1}"}}}}, oaiMsg{Role: "tool", ToolCallID: id, Content: "still pending"})
	}
	l := buildAgentLedger(msgs)
	if !l.RepeatedCall || l.ToolRounds != 4 {
		t.Fatalf("loop not detected: %+v", l)
	}
	if err := l.CanContinue(3); err == nil {
		t.Fatal("expected round limit")
	}
}

func TestActiveMessagesIgnoresOlderToolHistory(t *testing.T) {
	var msgs []oaiMsg
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("old%d", i)
		msgs = append(msgs,
			oaiMsg{Role: "assistant", ToolCalls: []map[string]any{{"id": id, "type": "function", "function": map[string]any{"name": "old", "arguments": "{}"}}}},
			oaiMsg{Role: "tool", ToolCallID: id, Content: "done"},
		)
	}
	msgs = append(msgs, oaiMsg{Role: "user", Content: "continue with a new model"})
	full := buildAgentLedger(msgs)
	active := buildAgentLedger(activeMessages(msgs))
	if full.ToolRounds < 20 {
		t.Fatalf("expected full history tools, got %d", full.ToolRounds)
	}
	if active.ToolRounds != 0 {
		t.Fatalf("new user turn should reset round limit scope, got %d", active.ToolRounds)
	}
	if err := active.CanContinue(16); err != nil {
		t.Fatalf("new user turn blocked by old history: %v", err)
	}
}

func TestCompletionGuardRejectsPendingAndUnsupportedSuccess(t *testing.T) {
	l := buildAgentLedger([]oaiMsg{
		{Role: "assistant", ToolCalls: []map[string]any{
			{"id": "p1", "type": "function", "function": map[string]any{"name": "deploy", "arguments": "{}"}},
		}},
	})
	if completionEvidenceAllows("Deployment completed successfully", l) {
		t.Fatal("pending action allowed as complete")
	}
}

func TestCompletionGuardRejectsUnsupportedSuccess(t *testing.T) {
	if completionEvidenceAllows("Installed, started, and verified successfully", buildAgentLedger(nil)) {
		t.Fatal("unsupported success allowed")
	}
	if !completionEvidenceAllows("I cannot confirm completion because no tool results were returned.", buildAgentLedger(nil)) {
		t.Fatal("honest incomplete response rejected")
	}
}

func TestActiveMessagesPreservesContiguousUserTurn(t *testing.T) {
	msgs := []oaiMsg{
		{Role: "system", Content: "Follow workspace rules."},
		{Role: "user", Content: "<system_reminder>\n<environment_limitations>not sandboxed</environment_limitations>\n</system_reminder>"},
		{Role: "user", Content: "<current_datetime>2026-12-31T14:44:57+08:00</current_datetime>\n\n[Ticketing System] 你先review一下吧，深入folder裡面的內容"},
		{Role: "user", Content: []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAA="}}}},
		{Role: "user", Content: "Image file at path iconblob.png"},
		{Role: "user", Content: []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,BBB="}}}},
		{Role: "user", Content: "<system_reminder>IMPORTANT: There are additional deferred tools available to you.</system_reminder>"},
	}

	active := activeMessages(msgs)
	if len(active) != 6 {
		t.Fatalf("expected all 6 contiguous user messages, got %d", len(active))
	}
	prompt := currentUserTaskPrompt(msgs, "")
	if !strings.Contains(prompt, "你先review一下吧") {
		t.Fatalf("currentUserTaskPrompt dropped user question: %q", prompt)
	}
	if !strings.Contains(prompt, "deferred tools") {
		t.Fatalf("currentUserTaskPrompt missing trailing reminder: %q", prompt)
	}
	if strings.Contains(strings.ToLower(prompt), "<system_reminder>") || strings.Contains(strings.ToLower(prompt), "</system_reminder>") {
		t.Fatalf("currentUserTaskPrompt leaked raw <system_reminder> tag to upstream: %q", prompt)
	}
	_, atts := flattenPromptMessages(active, nil)
	if len(atts) != 2 {
		t.Fatalf("expected 2 attachments preserved from activeMessages, got %d", len(atts))
	}
}

func TestActiveMessagesIsolatesPriorTurnsAndHandlesInterleavedDeveloper(t *testing.T) {
	msgs := []oaiMsg{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "turn-1 question"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "old1", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}}}},
		{Role: "tool", ToolCallID: "old1", Content: "old result"},
		{Role: "assistant", Content: "turn-1 answer"},
		{Role: " User ", Content: "turn-2 primary question"},
		{Role: "developer", Content: "turn-2 inline hint"},
		{Role: "user", Content: "turn-2 trailing reminder"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "new1", "type": "function", "function": map[string]any{"name": "list_dir", "arguments": "{}"}}}},
		{Role: "tool", ToolCallID: "new1", Content: "new result"},
	}

	active := activeMessages(msgs)
	if len(active) != 5 {
		t.Fatalf("expected active slice starting at turn-2 primary question (len=5), got len=%d: %+v", len(active), active)
	}
	if got := contentToString(active[0].Content); got != "turn-2 primary question" {
		t.Fatalf("active[0] = %q, want turn-2 primary question", got)
	}
	ledger := buildAgentLedger(active)
	if ledger.ToolRounds != 1 || len(ledger.Completed) != 1 || ledger.Completed[0].ID != "new1" {
		t.Fatalf("expected only turn-2 tool round in active ledger, got %+v", ledger)
	}
	prompt := currentUserTaskPrompt(msgs, "")
	if strings.Contains(prompt, "turn-1 question") {
		t.Fatalf("currentUserTaskPrompt leaked turn-1 question: %q", prompt)
	}
	if !strings.Contains(prompt, "turn-2 primary question") || !strings.Contains(prompt, "turn-2 trailing reminder") {
		t.Fatalf("currentUserTaskPrompt missing turn-2 user parts: %q", prompt)
	}
}

func TestConversationTitleSkipsLeadingSystemReminders(t *testing.T) {
	msgs := []oaiMsg{
		{Role: "system", Content: "system rules"},
		{Role: "user", Content: "<system_reminder>\n<environment_limitations>not sandboxed</environment_limitations>\n</system_reminder>"},
		{Role: "user", Content: "<current_datetime>2026-12-31T14:44:57+08:00</current_datetime>\n\n[Ticketing System] Review folder contents\n\n<system_reminder>workspace tree</system_reminder>"},
	}
	got := conversationTitle(msgs)
	if got != "[Ticketing System] Review folder contents" {
		t.Fatalf("conversationTitle = %q, want %q", got, "[Ticketing System] Review folder contents")
	}

	onlyReminder := []oaiMsg{
		{Role: "user", Content: "<system_reminder>only metadata</system_reminder>"},
	}
	if fb := conversationTitle(onlyReminder); !strings.Contains(fb, "only metadata") {
		t.Fatalf("fallback title lost metadata-only message: %q", fb)
	}
}

func TestSlidingWindowPinsOpeningUserTurnText(t *testing.T) {
	msgs := []oaiMsg{
		{Role: "system", Content: "short sys"},
		{Role: "user", Content: "<system_reminder><environment_limitations>env note</environment_limitations></system_reminder>"},
		{Role: "user", Content: "PRIMARY_OPENING_QUESTION: review Ticketing System"},
		{Role: "user", Content: "<system_reminder>" + strings.Repeat("deferred tool schema ", 60) + "</system_reminder>"},
		{Role: "assistant", Content: strings.Repeat("middle assistant response ", 180)},
		{Role: "user", Content: strings.Repeat("middle user follow-up ", 180)},
		{Role: "assistant", Content: "latest assistant turn"},
		{Role: "user", Content: "latest user turn"},
	}

	out, truncated, err := slidingWindow(msgs, 160)
	if err != nil {
		t.Fatalf("slidingWindow returned error: %v", err)
	}
	if !truncated {
		t.Fatal("expected slidingWindow to truncate long middle turns")
	}
	joined, _ := flattenPromptMessages(out, nil)
	if !strings.Contains(joined, "PRIMARY_OPENING_QUESTION: review Ticketing System") {
		t.Fatalf("slidingWindow dropped substantive opening user prompt: %q", joined)
	}
}
