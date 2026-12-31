package web

import (
	"fmt"
	"strings"
	"testing"
)

func TestCanonicalToolArgumentsDeduplicateEquivalentJSON(t *testing.T) {
	ledger := agentLedger{Completed: []toolEvidence{{
		Name:      "workspace_write_file",
		Arguments: `{"path":"main.go","content":"x"}`,
	}}}
	if !ledger.hasCompleted("workspace_write_file", ` { "content":"x", "path":"main.go" } `) {
		t.Fatal("equivalent JSON arguments were not deduplicated")
	}
}

func TestFilterCompletedCallsKeepsNewArguments(t *testing.T) {
	ledger := agentLedger{Completed: []toolEvidence{{
		Name:      "workspace_write_file",
		Arguments: `{"path":"main.go","content":"old"}`,
	}}}
	calls := []detectedToolCall{
		{Name: "workspace_write_file", Arguments: []byte(`{"path":"main.go","content":"old"}`)},
		{Name: "workspace_write_file", Arguments: []byte(`{"path":"main.go","content":"new"}`)},
	}
	got := filterCompletedCalls(calls, ledger)
	if len(got) != 1 || string(got[0].Arguments) != `{"path":"main.go","content":"new"}` {
		t.Fatalf("unexpected filtered calls: %#v", got)
	}
}

func TestRouterContextStaysCompact(t *testing.T) {
	ledger := agentLedger{Completed: []toolEvidence{{
		ID: "call_1", Name: "workspace_write_file", Arguments: `{"path":"main.go"}`, Result: "written successfully",
	}}}
	ctx := ledger.RouterContext()
	if len(ctx) > 2000 {
		t.Fatalf("router context unexpectedly large: %d bytes", len(ctx))
	}
	if len(ctx) == 0 {
		t.Fatal("router context is empty")
	}
}

func TestRouterContextCapsLargeMultiRoundLedgerAndPreservesRecentResults(t *testing.T) {
	completed := make([]toolEvidence, 0, 25)
	for i := 0; i < 25; i++ {
		completed = append(completed, toolEvidence{
			ID:        fmt.Sprintf("call_%02d", i),
			Name:      "view",
			Arguments: fmt.Sprintf(`{"path":"file_%02d.yml"}`, i),
			Result:    fmt.Sprintf("HEAD_%02d ", i) + strings.Repeat("payload-content-line ", 180) + fmt.Sprintf("TAIL_%02d", i),
		})
	}
	ctx := (agentLedger{Completed: completed}).RouterContext()
	if len(ctx) > maxRouterContextBytes+512 {
		t.Fatalf("RouterContext exceeded bounded budget: got %d bytes, max ~%d", len(ctx), maxRouterContextBytes)
	}
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("call_%02d", i)
		if !strings.Contains(ctx, id) {
			t.Fatalf("RouterContext dropped completed call id %q needed for dedup", id)
		}
	}
	// Most recent completed tool result should preserve its head/tail details.
	if !strings.Contains(ctx, "HEAD_24") || !strings.Contains(ctx, "TAIL_24") {
		t.Fatalf("RouterContext lost latest tool result content: %s", ctx[len(ctx)-300:])
	}
}
