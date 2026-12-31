package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestServerForAutoCleanup(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
	return &Server{
		sessions:            openSessionStore(),
		userSessions:        openUserSessionStore(30 * time.Minute),
		sessionResolver:     openSessionResolver(),
		conversationManager: openConversationManager(),
	}
}

func TestAutoCleanupActiveSetProtectsInUse(t *testing.T) {
	s := newTestServerForAutoCleanup(t)

	s.conversationManager.Record("conv-active", "acc1", "active convo")
	s.conversationManager.Record("conv-idle", "acc1", "idle convo")
	s.userSessions.Put("", "alice", "conv-user", "sess-user", "acc1")

	// Simulate activity: active convo touched recently, idle long ago.
	cm := s.conversationManager
	cm.mu.Lock()
	entry := cm.data["conv-active"]
	entry.LastUsedAt = time.Now().UTC()
	cm.data["conv-active"] = entry
	idle := cm.data["conv-idle"]
	idle.LastUsedAt = time.Now().UTC().Add(-48 * time.Hour)
	cm.data["conv-idle"] = idle
	cm.mu.Unlock()

	active := s.activeConversationSet(24 * time.Hour)

	if !active["conv-active"] {
		t.Error("conv-active (recently used) should be protected")
	}
	if !active["conv-user"] {
		t.Error("conv-user (active user session) should be protected")
	}
	if active["conv-idle"] {
		t.Error("conv-idle (48h unused) should be cleanable")
	}
}

func TestAutoCleanupWhitelistProtects(t *testing.T) {
	s := newTestServerForAutoCleanup(t)
	s.conversationManager.Record("conv-pinned", "acc1", "pinned")
	s.conversationManager.Whitelist("conv-pinned")

	active := s.activeConversationSet(0)
	if !active["conv-pinned"] {
		t.Error("whitelisted conversation must never be cleaned")
	}
}

func TestUnbindByConversationRemovesBindings(t *testing.T) {
	s := newTestServerForAutoCleanup(t)

	// Two different tenants each hold a binding to the same cloud conversation
	// conv-x. UnbindByConversation is global maintenance (a deleted cloud
	// conversation must be unbound for everyone), so it removes both.
	reqFor := func(key string) *http.Request {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		return r
	}
	tenantA := tenantFromRequest(reqFor("key-a"))
	tenantB := tenantFromRequest(reqFor("key-b"))
	s.sessionResolver.Bind("sess-1", "conv-x", "acc1", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "hi"}}}, "", reqFor("key-a"))
	s.sessionResolver.Bind("sess-2", "conv-x", "acc1", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "hello"}}}, "", reqFor("key-b"))
	s.sessionResolver.Bind("sess-3", "conv-y", "acc1", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "other"}}}, "", reqFor("key-a"))

	if removed := s.sessionResolver.UnbindByConversation("conv-x"); removed != 2 {
		t.Fatalf("expected 2 unbinds, got %d", removed)
	}
	if _, ok := s.sessionResolver.GetSession(tenantA, "sess-1"); ok {
		t.Error("sess-1 should be gone")
	}
	if _, ok := s.sessionResolver.GetSession(tenantB, "sess-2"); ok {
		t.Error("sess-2 should be gone")
	}
	if _, ok := s.sessionResolver.GetSession(tenantA, "sess-3"); !ok {
		t.Error("sess-3 bound to conv-y must survive")
	}
}

func TestWhitelistPersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations.json")
	t.Setenv("M365_CONVERSATION_CACHE", path)

	cm1 := openConversationManager()
	cm1.Record("conv-pinned", "acc1", "pinned")
	cm1.Whitelist("conv-pinned")
	cm1.Record("conv-plain", "acc1", "plain")
	if err := cm1.persist.flushNowBlocking(); err != nil {
		t.Fatal(err)
	}

	cm2 := openConversationManager()
	if !cm2.IsWhitelisted("conv-pinned") {
		t.Error("whitelist entry conv-pinned must survive reload")
	}
	if cm2.IsWhitelisted("conv-b") {
		t.Error("unwhitelisted conv-b must not survive reload")
	}
}

func TestWhitelistPersistsWithoutOtherActivity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations.json")
	t.Setenv("M365_CONVERSATION_CACHE", path)

	cm1 := openConversationManager()
	cm1.Whitelist("conv-a")
	cm1.Whitelist("conv-b")
	cm1.Unwhitelist("conv-b")
	if err := cm1.persist.flushNowBlocking(); err != nil {
		t.Fatal(err)
	}

	cm2 := openConversationManager()
	if !cm2.IsWhitelisted("conv-a") {
		t.Error("whitelist entry conv-a must survive reload without unrelated Record activity")
	}
	if cm2.IsWhitelisted("conv-b") {
		t.Error("unwhitelisted conv-b must not survive reload")
	}
}

func TestAutoCleanupDisabledEnv(t *testing.T) {
	t.Setenv("M365_AUTO_CLEANUP", "0")
	s := newTestServerForAutoCleanup(t)
	s.StartAutoCleanup()
}

func TestLegacyConversationFileLoads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations.json")
	legacy := `{
  "conv-old": {
    "id": "conv-old",
    "accountId": "acc1",
    "createdAt": "2026-08-01T00:00:00Z",
    "lastUsedAt": "2026-08-01T00:00:00Z",
    "title": "legacy"
  }
}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("M365_CONVERSATION_CACHE", path)

	cm := openConversationManager()
	if _, ok := cm.data["conv-old"]; !ok {
		t.Error("legacy conversation file must still load")
	}
}

func TestConversationTitleStaysSmall(t *testing.T) {
	huge := strings.Repeat("prompt-filler ", 40000)
	cm := openConversationManager()
	cm.Record("conv-huge", "acc1", huge)
	if got := len([]rune(cm.data["conv-huge"].Title)); got > 130 {
		t.Fatalf("stored Title has %d runes, want at most 130", got)
	}
	if cm.data["conv-huge"].Title == huge {
		t.Fatal("full prompt must not be retained as the conversation title")
	}
	if got := cm.data["conv-huge"].Title; got != "" && !strings.HasPrefix(got, "prompt-filler") {
		t.Fatalf("title should still read like the prompt head, got %q", got)
	}
}

func TestContentToStringAndParseContentHandleNil(t *testing.T) {
	if got := contentToString(nil); got != "" {
		t.Fatalf("contentToString(nil) = %q, want empty string", got)
	}
	if txt, atts := parseContent(nil); txt != "" || len(atts) != 0 {
		t.Fatalf("parseContent(nil) = (%q, %d), want empty", txt, len(atts))
	}
	a := oaiMsg{Role: "assistant", Content: nil, ToolCalls: []map[string]any{{"id": "c1", "function": map[string]any{"name": "view", "arguments": `{"path":"a"}`}}}}
	b := oaiMsg{Role: "assistant", Content: "", ToolCalls: []map[string]any{{"id": "c1", "function": map[string]any{"name": "view", "arguments": `{"path":"a"}`}}}}
	if !messagesEqual(a, b) {
		t.Fatal("messagesEqual rejected equivalent assistant tool_calls with nil vs empty content")
	}
	c := oaiMsg{Role: "assistant", Content: "done", ToolCalls: nil}
	d := oaiMsg{Role: "assistant", Content: "done", ToolCalls: []map[string]any{}}
	if !messagesEqual(c, d) {
		t.Fatal("messagesEqual rejected equivalent assistant message with nil vs empty ToolCalls slice")
	}
}

func TestAutoCleanupGatewayScopeNeverDeletesManualConversations(t *testing.T) {
	s := newTestServerForAutoCleanup(t)
	now := time.Now().UTC()

	// Record Gateway-managed conversations with controlled ages.
	recordAged := func(id string, age time.Duration) {
		s.conversationManager.Record(id, "acc1", id)
		s.conversationManager.mu.Lock()
		rec := s.conversationManager.data[id]
		rec.CreatedAt = now.Add(-age)
		rec.LastUsedAt = now.Add(-age)
		s.conversationManager.data[id] = rec
		s.conversationManager.mu.Unlock()
	}
	recordAged("gw-active", 10*time.Minute)
	recordAged("gw-stale", 30*time.Hour)
	recordAged("gw-idle-newest", 3*time.Hour)
	recordAged("gw-idle-mid1", 4*time.Hour)
	recordAged("gw-idle-mid2", 6*time.Hour)
	recordAged("gw-idle-oldest", 10*time.Hour)

	var mu sync.Mutex
	cloudChats := map[string]int64{
		"manual-work-old": now.Add(-72 * time.Hour).UnixMilli(),
		"manual-work-new": now.Add(-5 * time.Hour).UnixMilli(),
		"gw-active":       now.Add(-10 * time.Minute).UnixMilli(),
		"gw-stale":        now.Add(-30 * time.Hour).UnixMilli(),
		"gw-idle-newest":  now.Add(-3 * time.Hour).UnixMilli(),
		"gw-idle-mid1":    now.Add(-4 * time.Hour).UnixMilli(),
		"gw-idle-mid2":    now.Add(-6 * time.Hour).UnixMilli(),
		"gw-idle-oldest":  now.Add(-10 * time.Hour).UnixMilli(),
	}
	deleted := map[string]bool{}
	cloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Action         string `json:"action"`
			ConversationID string `json:"conversationId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch req.Action {
		case "RefreshNavPane":
			chats := make([]map[string]any, 0, len(cloudChats))
			for id, ts := range cloudChats {
				chats = append(chats, map[string]any{"conversationId": id, "createTimeUtc": float64(ts)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"store": map[string]any{
					"conversationPageHistoryList": map[string]any{"chats": chats},
				},
			})
		case "DeleteConversation":
			deleted[req.ConversationID] = true
			delete(cloudChats, req.ConversationID)
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloudServer.Close()

	endpoint, _ := url.Parse(cloudServer.URL)
	oldClient := m365CloudClient
	client := NewM365CloudClient("cid", "tid", "rt")
	client.accessToken = "tok"
	client.expiresAt = time.Now().Add(time.Hour)
	client.httpClient = &http.Client{Transport: continuityRoundTripper{endpoint: endpoint}}
	m365CloudClient = client
	t.Cleanup(func() { m365CloudClient = oldClient })

	// Default scope is "gateway": keep newest 2 idle Gateway chats within 24h.
	s.autoCleanupOnce(24*time.Hour, 2)

	for _, mustSurvive := range []string{"manual-work-old", "manual-work-new", "gw-active", "gw-idle-newest", "gw-idle-mid1"} {
		if deleted[mustSurvive] {
			t.Errorf("conversation %q must NOT be deleted by gateway-scoped cleanup", mustSurvive)
		}
	}
	for _, mustDelete := range []string{"gw-stale", "gw-idle-mid2", "gw-idle-oldest"} {
		if !deleted[mustDelete] {
			t.Errorf("idle/stale gateway conversation %q should have been deleted; deleted=%v", mustDelete, deleted)
		}
	}
}
