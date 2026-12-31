package web

import (
	"strings"
	"testing"
)

func TestIsNoToolNeededResponse(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"NO_TOOL_NEEDED", true},
		{"  no_tool_needed\n", true},
		{"I do not need a tool.", false},
		{"The marker NO_TOOL_NEEDED appeared in the document.", false},
	} {
		if got := isNoToolNeededResponse(tc.text); got != tc.want {
			t.Errorf("isNoToolNeededResponse(%q)=%t, want %t", tc.text, got, tc.want)
		}
	}
}

func TestParseModelToolDecisionAutoAndParallel(t *testing.T) {
	calls, ok := parseModelToolDecision(`{"calls":[{"name":"get_weather","arguments":{"city":"Beijing"}},{"name":"get_time","arguments":{"city":"Beijing"}}]}`, testTools(), "auto")
	if !ok || len(calls) != 2 {
		t.Fatalf("calls=%v ok=%v", calls, ok)
	}
}
func TestParseModelToolDecisionNoCall(t *testing.T) {
	calls, ok := parseModelToolDecision(`{"calls":[]}`, testTools(), "auto")
	if !ok || len(calls) != 0 {
		t.Fatalf("calls=%v ok=%v", calls, ok)
	}
}
func TestModelToolRouterPromptMarksCompletedResults(t *testing.T) {
	p := modelToolRouterPrompt(`assistant tool_calls: [...]
tool[call_x]: 2026-07-18`, testTools(), "auto")
	if !strings.Contains(p, "Completed evidence must not be repeated") || !strings.Contains(p, "tool[call_x]: 2026-07-18") || !strings.Contains(p, "unfinished work remains") {
		t.Fatalf("missing multi-turn evidence constraint: %s", p)
	}
}

func TestParseModelToolDecisionRejectsBadSchema(t *testing.T) {
	calls, ok := parseModelToolDecision("```json\n{\"calls\":[{\"name\":\"get_weather\",\"arguments\":{\"city\":2}}]}\n```", testTools(), "auto")
	if !ok || len(calls) != 0 {
		t.Fatalf("calls=%v ok=%v", calls, ok)
	}
}

func TestParseModelToolDecisionMultiLineCallToolAndNestedParens(t *testing.T) {
	tools := []map[string]any{
		{"type": "function", "function": map[string]any{
			"name": "view",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"path": map[string]any{"type": "string"}},
				"required":   []any{"path"},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name": "powershell",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []any{"command"},
			},
		}},
	}
	multi := "CALL_TOOL: view({\"path\":\"a.yml\"})\nCALL_TOOL: view({\"path\":\"b.yml\"})\nCALL_TOOL: powershell({\"command\":\"Get-ChildItem (Join-Path $root 'agents')\"})"
	calls, ok := parseModelToolDecision(multi, tools, "auto")
	if !ok || len(calls) != 3 {
		t.Fatalf("expected 3 parsed CALL_TOOL calls, got ok=%v len=%d calls=%+v", ok, len(calls), calls)
	}
	if calls[0].Name != "view" || calls[1].Name != "view" || calls[2].Name != "powershell" {
		t.Fatalf("unexpected call names: %+v", calls)
	}
}

func TestCompactToolDefsJSONTrimsProseButKeepsSchema(t *testing.T) {
	longDesc := strings.Repeat("Detailed usage instructions with long examples. ", 40)
	longPropDesc := strings.Repeat("Very long parameter documentation. ", 20)
	tools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":        "view",
			"description": longDesc,
			"parameters": map[string]any{
				"type":     "object",
				"required": []any{"path"},
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": longPropDesc,
						"enum":        []any{"a", "b"},
					},
				},
			},
		},
	}}
	compacted := string(compactToolDefsJSON(tools))
	if len(compacted) >= len(longDesc) {
		t.Fatalf("compactToolDefsJSON did not shrink verbose tool description: compacted_len=%d", len(compacted))
	}
	for _, want := range []string{`"name":"view"`, `"required":["path"]`, `"type":"string"`, `"enum":["a","b"]`} {
		if !strings.Contains(compacted, want) {
			t.Fatalf("compactToolDefsJSON dropped schema detail %q: %s", want, compacted)
		}
	}
	// Ensure caller map was not mutated.
	if tools[0]["function"].(map[string]any)["description"] != longDesc {
		t.Fatal("compactToolDefsJSON mutated caller tool map")
	}
}
