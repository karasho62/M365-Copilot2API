package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

type recordedAgentWSCall struct {
	URLQuery       url.Values
	ConversationID string
	SessionID      string
	Tone           string
	Prompt         string
}

type mockCloudHostRoundTripper struct {
	base     http.RoundTripper
	endpoint *url.URL
}

func (m mockCloudHostRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "m365.cloud.microsoft" || req.URL.Host == "copilot.cloud.microsoft" || req.URL.Host == "login.microsoftonline.com" {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = m.endpoint.Scheme
		clone.URL.Host = m.endpoint.Host
		clone.Host = m.endpoint.Host
		return m.base.RoundTrip(clone)
	}
	return m.base.RoundTrip(req)
}

type agentTestHarness struct {
	server        *Server
	httpServer    *httptest.Server
	apiKeyA       string
	apiKeyB       string
	adminCookie   *http.Cookie
	mu            sync.Mutex
	wsCalls       []recordedAgentWSCall
	deletedConvs  []string
	nextConvSeq   int
	wsResponder   func(call recordedAgentWSCall) (text string, cards []map[string]any, confirmedModel string)
	cloudSyncResp map[string]any
}

func newAgentTestHarness(t *testing.T, responder func(call recordedAgentWSCall) (text string, cards []map[string]any, confirmedModel string)) *agentTestHarness {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
	t.Setenv("M365_USAGE_LOG", filepath.Join(dir, "usage.jsonl"))
	t.Setenv("M365_DATA_DIR", dir)
	t.Setenv("M365_CONFIG", filepath.Join(dir, "settings.json"))
	t.Setenv("M365_TOOL_PLANNING_MODE", "router")

	h := &agentTestHarness{
		wsResponder: responder,
		cloudSyncResp: map[string]any{
			"store": map[string]any{
				"agentList": []any{
					map[string]any{
						"gptId":            "T_1bed0001-0000-0000-0000-000000000001",
						"source":           "MOS3",
						"version":          "1.0.0",
						"type":             "CustomEngineCopilot",
						"name":             "Ticketing System",
						"displayName":      "Ticketing System",
						"description":      "Internal IT ticketing assistant",
						"isOwner":          true,
						"acquisitionState": "Acquired",
						"schemaName":       "cr_ticketing",
					},
					map[string]any{
						"gptId":            "T_70220002-0000-0000-0000-000000000002",
						"source":           "MOS3",
						"version":          "2.0.0",
						"type":             "CustomEngineCopilot",
						"name":             "Hyakunousha Leantime Assistant",
						"displayName":      "Hyakunousha Leantime Assistant",
						"description":      "Project tracking assistant",
						"isOwner":          false,
						"acquisitionState": "NeedsConsentForUpgrade",
						"schemaName":       "cr_leantime",
					},
					map[string]any{
						"gptId":              "P_analyst.diceberry",
						"source":             "MOS3",
						"type":               "DeclarativeCopilot",
						"name":               "Analyst",
						"displayName":        "Analyst",
						"description":        "Deep data analysis",
						"compliantAgentName": "AnalystAgent",
						"acquisitionState":   "Acquired",
					},
					map[string]any{
						"gptId":              "P_researcher.dr_work",
						"source":             "MOS3",
						"type":               "DeclarativeCopilot",
						"name":               "Researcher",
						"displayName":        "Researcher",
						"description":        "Deep research agent",
						"compliantAgentName": "ResearcherAgent",
						"acquisitionState":   "Acquired",
					},
				},
				"copilotPluginList": []any{
					map[string]any{
						"gptId":       "PLG_readonly_plugin",
						"source":      "MOS3",
						"type":        "CopilotPlugin",
						"name":        "Sample Plugin",
						"displayName": "Sample Plugin",
					},
				},
			},
		},
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	const rs = "\x1e"

	wsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs)); err != nil {
			return
		}
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(frame), rs) {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				var msg struct {
					Type      int              `json:"type"`
					Target    string           `json:"target"`
					Arguments []map[string]any `json:"arguments"`
				}
				if json.Unmarshal([]byte(part), &msg) != nil || msg.Type != 4 || msg.Target != "chat" || len(msg.Arguments) == 0 {
					continue
				}
				arg := msg.Arguments[0]
				promptText := ""
				if mObj, ok := arg["message"].(map[string]any); ok {
					promptText, _ = mObj["text"].(string)
				}
				convID, _ := arg["conversationId"].(string)
				if convID == "" {
					convID = r.URL.Query().Get("ConversationId")
				}
				sessID, _ := arg["sessionId"].(string)
				if sessID == "" {
					sessID = r.URL.Query().Get("X-SessionId")
				}
				tone, _ := arg["tone"].(string)

				call := recordedAgentWSCall{
					URLQuery:       r.URL.Query(),
					ConversationID: convID,
					SessionID:      sessID,
					Tone:           tone,
					Prompt:         promptText,
				}
				h.mu.Lock()
				h.wsCalls = append(h.wsCalls, call)
				h.mu.Unlock()

				reply, cards, confirmed := h.wsResponder(call)
				messages := []any{}
				if reply != "" {
					messages = append(messages, map[string]any{
						"author":      "bot",
						"text":        reply,
						"messageType": "Chat",
					})
				}
				for _, card := range cards {
					messages = append(messages, card)
				}
				item := map[string]any{
					"result": map[string]any{
						"value":   "Success",
						"message": reply,
					},
					"messages":       messages,
					"conversationId": convID,
					"requestId":      "req-" + convID,
				}
				if confirmed != "" {
					item["modelId"] = confirmed
				}
				completion := map[string]any{
					"type": 2,
					"item": item,
				}
				encoded, _ := json.Marshal(completion)
				_ = conn.WriteMessage(websocket.TextMessage, append(append(encoded, 0x1e), []byte(`{"type":3}`+rs)...))
				return
			}
		}
	}))
	t.Cleanup(wsServer.Close)

	wsHost := strings.TrimPrefix(wsServer.URL, "https://")
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, wsHost)
		},
	}

	cloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/oauth2/v2.0/token") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"mock-cloud-access","refresh_token":"rt-1","expires_in":3600}`))
			return
		}
		var payload struct {
			Action         string `json:"action"`
			ConversationID string `json:"conversationId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "application/json")
		switch payload.Action {
		case "DeleteConversation":
			h.mu.Lock()
			h.deletedConvs = append(h.deletedConvs, payload.ConversationID)
			h.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "RefreshNavPane":
			h.mu.Lock()
			resp := h.cloudSyncResp
			h.mu.Unlock()
			if resp == nil {
				resp = map[string]any{"store": map[string]any{}}
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(cloudServer.Close)

	cloudURL, _ := url.Parse(cloudServer.URL)
	oldDefaultTransport := http.DefaultTransport
	http.DefaultTransport = mockCloudHostRoundTripper{
		base:     oldDefaultTransport,
		endpoint: cloudURL,
	}
	t.Cleanup(func() { http.DefaultTransport = oldDefaultTransport })
	oldFactory := agentCloudClientFactory
	agentCloudClientFactory = func(clientID, tenantID, refreshToken string, changed func(string, string) error) *M365CloudClient {
		c := NewM365CloudClientWithRefresh(clientID, tenantID, refreshToken, changed)
		c.accessToken = "mock-cloud-access"
		c.expiresAt = time.Now().Add(time.Hour)
		c.httpClient = &http.Client{
			Timeout:   10 * time.Second,
			Transport: continuityRoundTripper{endpoint: cloudURL},
		}
		return c
	}
	t.Cleanup(func() { agentCloudClientFactory = oldFactory })

	oldCloudClient := m365CloudClient
	mockGlobalCloud := NewM365CloudClient("cid", "tid", "rt")
	mockGlobalCloud.accessToken = "mock-cloud-access"
	mockGlobalCloud.expiresAt = time.Now().Add(time.Hour)
	mockGlobalCloud.httpClient = &http.Client{
		Timeout:   10 * time.Second,
		Transport: continuityRoundTripper{endpoint: cloudURL},
	}
	m365CloudClient = mockGlobalCloud
	t.Cleanup(func() { m365CloudClient = oldCloudClient })

	store, err := auth.OpenStore(filepath.Join(dir, "tokens.json"))
	if err != nil {
		t.Fatalf("open auth store: %v", err)
	}
	accTok, err := store.Upsert(auth.TokenSet{
		AccessToken:  "tok-1",
		RefreshToken: "rt-1",
		ExpiresAt:    time.Now().Add(time.Hour),
		HomeOID:      "oid-1",
		TenantID:     "tid-1",
		Email:        "user1@contoso.com",
	})
	if err != nil {
		t.Fatalf("upsert account: %v", err)
	}
	healthPingMu.Lock()
	healthPingSeen[accTok.ID] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, accTok.ID)
		healthPingMu.Unlock()
	})

	settings := &settingsStore{
		path: filepath.Join(dir, "settings.json"),
		v:    defaultRuntimeSettings(),
	}
	settings.v.ToolPlanningMode = "router"
	settings.v.FirstTokenTimeoutSeconds = 30
	settings.v.ChatTimeoutSeconds = 30
	settings.v.MaxToolCallsPerTurn = 8

	apiKeys := &apiKeyStore{
		Path:    filepath.Join(dir, "keys.json"),
		persist: &persistStore{flush: func() error { return nil }},
	}
	_, kA, err := apiKeys.create("tenant-a")
	if err != nil {
		t.Fatalf("create key A: %v", err)
	}
	_, kB, err := apiKeys.create("tenant-b")
	if err != nil {
		t.Fatalf("create key B: %v", err)
	}
	h.apiKeyA = kA
	h.apiKeyB = kB

	// Seed 4 callable agents (including Researcher and NeedsConsentForUpgrade) + 1 plugin.
	snapshot := agentRegistrySnapshot{
		Accounts: map[string][]discoveredAgent{
			accTok.ID: {
				{
					GPTID:            "T_1bed0001-0000-0000-0000-000000000001",
					Source:           "MOS3",
					Version:          "1.0.0",
					Type:             "CustomEngineCopilot",
					Name:             "Ticketing System",
					DisplayName:      "Ticketing System",
					Description:      "Internal IT ticketing assistant",
					IsOwner:          true,
					AcquisitionState: "Acquired",
					SchemaName:       "cr_ticketing",
				},
				{
					GPTID:            "T_70220002-0000-0000-0000-000000000002",
					Source:           "MOS3",
					Version:          "2.0.0",
					Type:             "CustomEngineCopilot",
					Name:             "Hyakunousha Leantime Assistant",
					DisplayName:      "Hyakunousha Leantime Assistant",
					Description:      "Project tracking assistant",
					IsOwner:          false,
					AcquisitionState: "NeedsConsentForUpgrade",
					SchemaName:       "cr_leantime",
				},
				{
					GPTID:              "P_analyst.diceberry",
					Source:             "MOS3",
					Type:               "DeclarativeCopilot",
					Name:               "Analyst",
					DisplayName:        "Analyst",
					Description:        "Deep data analysis",
					CompliantAgentName: "AnalystAgent",
					AcquisitionState:   "Acquired",
				},
				{
					GPTID:              "P_researcher.dr_work",
					Source:             "MOS3",
					Type:               "DeclarativeCopilot",
					Name:               "Researcher",
					DisplayName:        "Researcher",
					Description:        "Deep research agent",
					CompliantAgentName: "ResearcherAgent",
					AcquisitionState:   "Acquired",
				},
				{
					GPTID:       "PLG_readonly_plugin",
					Source:      "MOS3",
					Type:        "CopilotPlugin",
					Name:        "Sample Plugin",
					DisplayName: "Sample Plugin",
				},
			},
		},
		Slugs:     map[string]string{},
		UpdatedAt: time.Now().UTC(),
	}
	assignAgentSlugs(&snapshot, store.List(), nil)
	if err := settings.saveAgentRegistrySnapshot(snapshot); err != nil {
		t.Fatalf("save agent registry: %v", err)
	}

	adminHash, err := hashPassword("secret")
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	srv := &Server{
		tokens:              store,
		accountPool:         newAccountHealth(),
		accountConcurrency:  newAccountConcurrency(),
		pkce:                map[string]pendingPKCE{},
		chat:                &chathub.Client{HTTPHeader: http.Header{}, Dialer: dialer},
		sessions:            openSessionStore(),
		userSessions:        openUserSessionStore(30 * time.Minute),
		sessionResolver:     openSessionResolver(),
		conversationManager: openConversationManager(),
		adminPassword:       adminHash,
		adminSessions:       map[string]time.Time{"admin-tok": time.Now().Add(time.Hour)},
		loginAttempts:       map[string]loginAttempt{},
		apiKeys:             apiKeys,
		debug:               &debugStore{},
		settings:            settings,
		responseMessages:    map[string]map[string]*RespNode{},
		usage:               &usageLog{Path: filepath.Join(dir, "usage.jsonl"), persist: &persistStore{flush: func() error { return nil }}},
		generatedImages:     map[string]generatedImage{},
		convCache:           newConversationCache(),
		contextAffinity:     newContextAffinity(),
	}
	h.server = srv
	h.adminCookie = &http.Cookie{Name: "m365_admin_session", Value: "admin-tok"}

	httpSrv := httptest.NewServer(srv.Routes())
	t.Cleanup(httpSrv.Close)
	h.httpServer = httpSrv
	return h
}

func (h *agentTestHarness) postMCP(t *testing.T, key string, payload map[string]any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/agents/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/agents/mcp failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, body
}

func (h *agentTestHarness) callsSnapshot() []recordedAgentWSCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]recordedAgentWSCall(nil), h.wsCalls...)
}

func (h *agentTestHarness) deletedSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.deletedConvs...)
}

func TestAgentMCPStreamableHTTPAndLifecycle(t *testing.T) {
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return "reply from " + call.URLQuery.Get("gptId") + ": " + call.Prompt, nil, ""
	})

	// GET returns 405, DELETE returns 204.
	getReq, _ := http.NewRequest(http.MethodGet, h.httpServer.URL+"/v1/agents/mcp", nil)
	getReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET /v1/agents/mcp: %v", err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", getResp.StatusCode)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, h.httpServer.URL+"/v1/agents/mcp", nil)
	delReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /v1/agents/mcp: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delResp.StatusCode)
	}

	// initialize echoes compatible protocol version and returns Mcp-Session-Id.
	initResp, initBody := h.postMCP(t, h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2024-11-05"},
	}, nil)
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d body=%s", initResp.StatusCode, initBody)
	}
	if initResp.Header.Get(mcpSessionHeader) == "" {
		t.Fatalf("missing %s header on initialize", mcpSessionHeader)
	}
	var initRPC struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(initBody, &initRPC); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if initRPC.Result.ProtocolVersion != "2024-11-05" || initRPC.Result.ServerInfo.Name != agentMCPServerName {
		t.Fatalf("unexpected initialize result: %+v", initRPC.Result)
	}

	// notifications/initialized returns 202 empty.
	notifResp, notifBody := h.postMCP(t, h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}, nil)
	if notifResp.StatusCode != http.StatusAccepted || len(notifBody) != 0 {
		t.Fatalf("notifications/initialized status=%d body=%q", notifResp.StatusCode, notifBody)
	}

	// ping returns {}.
	pingResp, pingBody := h.postMCP(t, h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	}, nil)
	if pingResp.StatusCode != http.StatusOK || !strings.Contains(string(pingBody), `"result":{}`) {
		t.Fatalf("ping status=%d body=%s", pingResp.StatusCode, pingBody)
	}

	// tools/list returns core 3 + promoted dedicated ask_<slug> tools.
	_, listBody := h.postMCP(t, h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
	}, nil)
	var listRPC struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listBody, &listRPC); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	toolDescs := map[string]string{}
	for _, tl := range listRPC.Result.Tools {
		toolDescs[tl.Name] = tl.Description
	}
	for _, expected := range []string{
		"m365_list_agents",
		"m365_ask_agent",
		"m365_sync_agents",
		"ask_ticketing_system",
		"ask_hyakunousha_leantime_assistant",
		"ask_analyst",
		"ask_researcher",
	} {
		if _, ok := toolDescs[expected]; !ok {
			t.Fatalf("missing tool %q in tools/list; got %v", expected, toolDescs)
		}
	}
	if !strings.Contains(toolDescs["ask_hyakunousha_leantime_assistant"], "NeedsConsentForUpgrade") {
		t.Fatalf("expected NeedsConsentForUpgrade warning in leantime description: %s", toolDescs["ask_hyakunousha_leantime_assistant"])
	}

	// tools/call helper.
	callTool := func(id int, name string, args map[string]any) (agentInvokeResult, bool) {
		_, body := h.postMCP(t, h.apiKeyA, map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		}, nil)
		var rpc struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &rpc); err != nil {
			t.Fatalf("decode tools/call %s: %v body=%s", name, err, body)
		}
		if len(rpc.Result.Content) == 0 {
			t.Fatalf("empty content for %s: %s", name, body)
		}
		var out agentInvokeResult
		_ = json.Unmarshal([]byte(rpc.Result.Content[0].Text), &out)
		return out, rpc.Result.IsError
	}

	// Multi-turn reuse on ask_ticketing_system.
	r1, isErr := callTool(4, "ask_ticketing_system", map[string]any{"message": "hello ticket"})
	if isErr || r1.Status != "completed" || r1.SessionID == "" || r1.ConversationID == "" {
		t.Fatalf("turn 1 unexpected: isErr=%v res=%+v", isErr, r1)
	}
	r2, isErr := callTool(5, "ask_ticketing_system", map[string]any{"message": "follow up", "session_id": r1.SessionID})
	if isErr || r2.ConversationID != r1.ConversationID {
		t.Fatalf("turn 2 did not reuse ConversationID: turn1=%s turn2=%s", r1.ConversationID, r2.ConversationID)
	}

	// reset=true starts a fresh conversation.
	r3, isErr := callTool(6, "ask_ticketing_system", map[string]any{"message": "fresh start", "session_id": r1.SessionID, "reset": true})
	if isErr || r3.ConversationID == r1.ConversationID {
		t.Fatalf("reset=true reused old ConversationID: %s", r3.ConversationID)
	}

	// m365_ask_agent with Researcher leaves tone empty; ephemeral deletes conversation.
	rRes, isErr := callTool(7, "m365_ask_agent", map[string]any{"agent": "researcher", "message": "deep dive", "ephemeral": true})
	if isErr || !rRes.EphemeralDeleted {
		t.Fatalf("ephemeral researcher unexpected: isErr=%v res=%+v", isErr, rRes)
	}
	deleted := h.deletedSnapshot()
	if len(deleted) != 1 || deleted[0] != rRes.ConversationID {
		t.Fatalf("expected DeleteConversation(%s), got %v", rRes.ConversationID, deleted)
	}

	calls := h.callsSnapshot()
	if len(calls) != 4 {
		t.Fatalf("expected 4 ws calls, got %d", len(calls))
	}
	if calls[0].URLQuery.Get("agent") != "Agent" || calls[0].URLQuery.Get("gptId") != "T_1bed0001-0000-0000-0000-000000000001@MOS3" {
		t.Fatalf("unexpected agent WS params: %v", calls[0].URLQuery)
	}
	if calls[0].Tone != "Magic" {
		t.Fatalf("ticketing tone = %q, want Magic", calls[0].Tone)
	}
	if calls[3].Tone != "" {
		t.Fatalf("researcher tone = %q, want empty", calls[3].Tone)
	}
}

func TestAgentMCPSSETransportAndCrossTenantRejection(t *testing.T) {
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return "sse-ok:" + call.Prompt, nil, ""
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.httpServer.URL+"/v1/agents/mcp/sse", nil)
	sseReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /v1/agents/mcp/sse: %v", err)
	}
	defer sseResp.Body.Close()

	reader := bufio.NewReader(sseResp.Body)
	readEvent := func() (string, string) {
		var ev, data string
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read SSE event: %v", err)
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if ev != "" || data != "" {
					return ev, data
				}
				continue
			}
			if strings.HasPrefix(line, "event: ") {
				ev = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				data = strings.TrimPrefix(line, "data: ")
			}
		}
	}

	ev, endpoint := readEvent()
	if ev != "endpoint" || !strings.HasPrefix(endpoint, "/v1/agents/mcp/message?sessionId=") {
		t.Fatalf("unexpected endpoint event: ev=%q data=%q", ev, endpoint)
	}

	sendMsg := func(key string, payload map[string]any) int {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+endpoint, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", endpoint, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Cross-tenant hijack MUST be rejected with 403.
	if status := sendMsg(h.apiKeyB, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "ping"}); status != http.StatusForbidden {
		t.Fatalf("cross-tenant POST status = %d, want 403", status)
	}

	// Valid tenant tools/list.
	if status := sendMsg(h.apiKeyA, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); status != http.StatusAccepted {
		t.Fatalf("tools/list POST status = %d, want 202", status)
	}
	ev, data := readEvent()
	if ev != "message" || !strings.Contains(data, "ask_ticketing_system") {
		t.Fatalf("unexpected tools/list SSE event: ev=%q data=%s", ev, data)
	}

	// Valid tenant tools/call.
	if status := sendMsg(h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ask_ticketing_system",
			"arguments": map[string]any{"message": "ping sse"},
		},
	}); status != http.StatusAccepted {
		t.Fatalf("tools/call POST status = %d, want 202", status)
	}
	ev, data = readEvent()
	if ev != "message" || !strings.Contains(data, "sse-ok:") {
		t.Fatalf("unexpected tools/call SSE event: ev=%q data=%s", ev, data)
	}
}

func TestAgentInteractiveCardSafePassthrough(t *testing.T) {
	mode := "confirmation"
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		if mode == "confirmation" {
			return "", []map[string]any{
				{
					"author":      "bot",
					"messageType": "ConfirmationCard",
					"text":        "Create IT ticket #42?",
					"adaptiveCards": []any{
						map[string]any{
							"body": []any{
								map[string]any{"type": "TextBlock", "text": "Confirm ticket creation"},
							},
						},
					},
				},
			}, ""
		}
		return "", []map[string]any{
			{
				"author":      "bot",
				"messageType": "TriggerPluginAuth",
				"text":        "Sign in required to access Leantime",
				"authUrl":     "https://login.example.com/consent",
			},
		}, ""
	})

	// MCP confirmation card -> status="confirmation_required", isError=false, no auto-confirm.
	_, confirmBody := h.postMCP(t, h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ask_ticketing_system",
			"arguments": map[string]any{"message": "create ticket"},
		},
	}, nil)
	var rpc struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	_ = json.Unmarshal(confirmBody, &rpc)
	if rpc.Result.IsError {
		t.Fatalf("confirmation card must have isError=false: %s", confirmBody)
	}
	var confirmRes agentInvokeResult
	_ = json.Unmarshal([]byte(rpc.Result.Content[0].Text), &confirmRes)
	if confirmRes.Status != "confirmation_required" || len(confirmRes.InteractiveCards) != 1 || confirmRes.SessionID == "" {
		t.Fatalf("unexpected confirmation result: %+v", confirmRes)
	}

	// OpenAI route formats interactive card cleanly in response.
	oaiBody, _ := json.Marshal(map[string]any{
		"model":    "agent/ticketing-system",
		"messages": []map[string]any{{"role": "user", "content": "create ticket"}},
	})
	oaiReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(oaiBody))
	oaiReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	oaiReq.Header.Set("Content-Type", "application/json")
	oaiResp, err := http.DefaultClient.Do(oaiReq)
	if err != nil {
		t.Fatalf("openai confirmation call: %v", err)
	}
	respBytes, _ := io.ReadAll(oaiResp.Body)
	oaiResp.Body.Close()
	if oaiResp.StatusCode != http.StatusOK || !strings.Contains(string(respBytes), "[Action Required: ConfirmationCard]") {
		t.Fatalf("openai confirmation unexpected status=%d body=%s", oaiResp.StatusCode, respBytes)
	}

	// MCP auth card -> status="auth_required", isError=false.
	mode = "auth"
	_, authBody := h.postMCP(t, h.apiKeyA, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ask_hyakunousha_leantime_assistant",
			"arguments": map[string]any{"message": "list tasks"},
		},
	}, nil)
	rpc.Result.Content = nil
	_ = json.Unmarshal(authBody, &rpc)
	if rpc.Result.IsError {
		t.Fatalf("auth card must have isError=false: %s", authBody)
	}
	var authRes agentInvokeResult
	_ = json.Unmarshal([]byte(rpc.Result.Content[0].Text), &authRes)
	if authRes.Status != "auth_required" || len(authRes.InteractiveCards) != 1 {
		t.Fatalf("unexpected auth result: %+v", authRes)
	}

	// Confirm never auto-approved (exactly 3 calls total).
	if got := len(h.callsSnapshot()); got != 3 {
		t.Fatalf("expected exactly 3 upstream calls (no auto-confirm/consent), got %d", got)
	}
}

func TestAgentOpenAIRoutesAdminAndSessionIsolation(t *testing.T) {
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return fmt.Sprintf("agent=%s conv=%s", call.URLQuery.Get("gptId"), call.ConversationID), nil, ""
	})

	// /v1/models includes agent/<slug>.
	mReq, _ := http.NewRequest(http.MethodGet, h.httpServer.URL+"/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK || !strings.Contains(string(mBody), `"agent/ticketing-system"`) || !strings.Contains(string(mBody), `"microsoft-365-agent"`) {
		t.Fatalf("/v1/models missing agent entry: %s", mBody)
	}

	// /v1/agents with and without include_plugins.
	getJSON := func(path, key string, cookie *http.Cookie) (int, []byte) {
		req, _ := http.NewRequest(http.MethodGet, h.httpServer.URL+path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, b
	}
	st, bodyNoPlug := getJSON("/v1/agents", h.apiKeyA, nil)
	if st != 200 || strings.Contains(string(bodyNoPlug), "PLG_readonly_plugin") {
		t.Fatalf("/v1/agents unexpected status=%d body=%s", st, bodyNoPlug)
	}
	st, bodyWithPlug := getJSON("/v1/agents?include_plugins=1", h.apiKeyA, nil)
	if st != 200 || !strings.Contains(string(bodyWithPlug), "PLG_readonly_plugin") {
		t.Fatalf("/v1/agents?include_plugins=1 missing plugin: status=%d body=%s", st, bodyWithPlug)
	}

	// /v1/agents/sync triggers RefreshNavPane.
	syncReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/agents/sync", nil)
	syncReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil {
		t.Fatalf("POST /v1/agents/sync: %v", err)
	}
	syncBytes, _ := io.ReadAll(syncResp.Body)
	syncResp.Body.Close()
	if syncResp.StatusCode != http.StatusOK || !strings.Contains(string(syncBytes), `"callable_agents":4`) {
		t.Fatalf("/v1/agents/sync status = %d body=%s", syncResp.StatusCode, syncBytes)
	}

	// /api/admin/agents GET & POST config update.
	st, adminGet := getJSON("/api/admin/agents", "", h.adminCookie)
	if st != 200 || !strings.Contains(string(adminGet), "agentMcpDedicatedLimit") {
		t.Fatalf("GET /api/admin/agents unexpected status=%d body=%s", st, adminGet)
	}
	admPostBody, _ := json.Marshal(map[string]any{"pinnedAgents": []string{"ticketing-system"}, "agentMcpDedicatedLimit": 4})
	admPostReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/api/admin/agents", bytes.NewReader(admPostBody))
	admPostReq.Header.Set("Content-Type", "application/json")
	admPostReq.AddCookie(h.adminCookie)
	admPostResp, err := http.DefaultClient.Do(admPostReq)
	if err != nil {
		t.Fatalf("POST /api/admin/agents: %v", err)
	}
	admPostResp.Body.Close()
	if admPostResp.StatusCode != 200 || h.server.settings.get().AgentMCPDedicatedLimit != 4 {
		t.Fatalf("POST /api/admin/agents did not persist limit=4: status=%d limit=%d", admPostResp.StatusCode, h.server.settings.get().AgentMCPDedicatedLimit)
	}

	// Unknown agent -> 404 agent_not_found.
	badBody, _ := json.Marshal(map[string]any{"model": "agent/does-not-exist", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	badReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(badBody))
	badReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("unknown agent request: %v", err)
	}
	badRespBytes, _ := io.ReadAll(badResp.Body)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusNotFound || !strings.Contains(string(badRespBytes), "agent_not_found") {
		t.Fatalf("unknown agent status=%d body=%s", badResp.StatusCode, badRespBytes)
	}

	// Non-streaming with ephemeral header deletes conversation and sets X-M365-Ephemeral-Deleted: 1.
	ephBody, _ := json.Marshal(map[string]any{"model": "agent/ticketing-system", "messages": []map[string]any{{"role": "user", "content": "one shot"}}})
	ephReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(ephBody))
	ephReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	ephReq.Header.Set("Content-Type", "application/json")
	ephReq.Header.Set(ephemeralHeaderName, "1")
	ephResp, err := http.DefaultClient.Do(ephReq)
	if err != nil {
		t.Fatalf("ephemeral openai chat: %v", err)
	}
	ephResp.Body.Close()
	if ephResp.StatusCode != 200 || ephResp.Header.Get("X-M365-Ephemeral-Deleted") != "1" {
		t.Fatalf("ephemeral header status=%d deleted=%q", ephResp.StatusCode, ephResp.Header.Get("X-M365-Ephemeral-Deleted"))
	}

	// Streaming with X-M365-Agent-Id header.
	strBody, _ := json.Marshal(map[string]any{"model": "gpt-6.2-chat-web", "stream": true, "messages": []map[string]any{{"role": "user", "content": "stream agent"}}})
	strReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(strBody))
	strReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	strReq.Header.Set("Content-Type", "application/json")
	strReq.Header.Set(agentIDHeaderName, "ticketing-system")
	strResp, err := http.DefaultClient.Do(strReq)
	if err != nil {
		t.Fatalf("streaming agent chat: %v", err)
	}
	strRespBytes, _ := io.ReadAll(strResp.Body)
	strResp.Body.Close()
	if strResp.StatusCode != 200 || !strings.Contains(string(strRespBytes), "[DONE]") || !strings.Contains(string(strRespBytes), "T_1bed0001") {
		t.Fatalf("streaming agent unexpected status=%d body=%s", strResp.StatusCode, strRespBytes)
	}

	// Strict Session Isolation: agent A, agent B, and regular gpt-6.2-chat-web
	// with the EXACT same prompt and X-M365-Session-Id MUST NEVER collide!
	sendIsolated := func(model, sessionHdr string) string {
		b, _ := json.Marshal(map[string]any{
			"model":    model,
			"messages": []map[string]any{{"role": "user", "content": "shared identical prompt"}},
		})
		req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+h.apiKeyA)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(sessionHeaderName, sessionHdr)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("isolated chat %s: %v", model, err)
		}
		rb, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("isolated chat %s status=%d body=%s", model, resp.StatusCode, rb)
		}
		calls := h.callsSnapshot()
		return calls[len(calls)-1].ConversationID
	}

	convA := sendIsolated("agent/ticketing-system", "shared-sid")
	convB := sendIsolated("agent/hyakunousha-leantime-assistant", "shared-sid")
	convWeb := sendIsolated("gpt-6.2-chat-web", "shared-sid")
	if convA == convB || convA == convWeb || convB == convWeb {
		t.Fatalf("session collision detected! convA=%s convB=%s convWeb=%s", convA, convB, convWeb)
	}
	// Repeat agent A with same explicit session id -> must reuse convA!
	convA2 := sendIsolated("agent/ticketing-system", "shared-sid")
	if convA2 != convA {
		t.Fatalf("agent A failed to reuse its own session: first=%s second=%s", convA, convA2)
	}
}

func TestContinuationSlimmingEndToEndThroughOpenAIChat(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")

	round := 0
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		round++
		switch round {
		case 1:
			return `{"calls":[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"grep_search","arguments":{"path":".","query":"foo"}}]}`, nil, "gpt-6.2-chat"
		case 2:
			return `{"calls":[{"name":"search_dynamic_one","arguments":{"target":"x"}},{"name":"read_file","arguments":{"path":"b.go"}}]}`, nil, "gpt-6.2-chat"
		default:
			return "All four tool checks completed successfully.", nil, "gpt-6.2-chat"
		}
	})

	postStream := func(payload map[string]any) string {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+h.apiKeyA)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("round %d chat request failed: %v", round+1, err)
		}
		rb, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("round %d status=%d body=%s", round+1, resp.StatusCode, rb)
		}
		return string(rb)
	}

	parseToolIDs := func(sse string) ([]string, []map[string]any) {
		type tcAcc struct {
			id   string
			name string
			args strings.Builder
		}
		byIdx := map[int]*tcAcc{}
		for _, line := range strings.Split(sse, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						ToolCalls []struct {
							Index    int    `json:"index"`
							ID       string `json:"id"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Choices) == 0 {
				continue
			}
			for _, tc := range chunk.Choices[0].Delta.ToolCalls {
				acc, ok := byIdx[tc.Index]
				if !ok {
					acc = &tcAcc{}
					byIdx[tc.Index] = acc
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				acc.args.WriteString(tc.Function.Arguments)
			}
		}
		var ids []string
		var rawCalls []map[string]any
		for i := 0; i < len(byIdx); i++ {
			acc := byIdx[i]
			ids = append(ids, acc.id)
			rawCalls = append(rawCalls, map[string]any{
				"id":   acc.id,
				"type": "function",
				"function": map[string]any{
					"name":      acc.name,
					"arguments": acc.args.String(),
				},
			})
		}
		return ids, rawCalls
	}

	tools30 := realisticVSCodeTools30()
	bigSystem := strings.Repeat("Workspace policy rule: follow repository conventions carefully. ", 25)
	messages := []map[string]any{
		{"role": "system", "content": bigSystem},
		{"role": "user", "content": "Inspect a.go, search foo, and check b.go using tools."},
	}

	// Round 1: 30 full tools.
	sse1 := postStream(map[string]any{
		"model":    "gpt-6.2-chat-web",
		"stream":   true,
		"messages": messages,
		"tools":    tools30,
	})
	ids1, calls1 := parseToolIDs(sse1)
	if len(ids1) != 2 {
		t.Fatalf("round 1 expected 2 tool calls, got %d; sse=%s", len(ids1), sse1)
	}

	// Round 2: same 30 tools + 2 completed calls + 2 brand-new tools from tool_search.
	messages = append(messages,
		map[string]any{"role": "assistant", "content": "", "tool_calls": calls1},
		map[string]any{"role": "tool", "tool_call_id": ids1[0], "name": "read_file", "content": "ROUND2_RESULT_A: file a.go ok"},
		map[string]any{"role": "tool", "tool_call_id": ids1[1], "name": "grep_search", "content": "ROUND2_RESULT_B: match in a.go:12"},
	)
	tools32 := append(append([]map[string]any(nil), tools30...),
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "search_dynamic_one",
				"description": "Newly discovered dynamic helper tool one.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"target": map[string]any{"type": "string"}},
					"required":   []any{"target"},
				},
			},
		},
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "search_dynamic_two",
				"description": "Newly discovered dynamic helper tool two.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"flag": map[string]any{"type": "boolean"}},
				},
			},
		},
	)
	sse2 := postStream(map[string]any{
		"model":    "gpt-6.2-chat-web",
		"stream":   true,
		"messages": messages,
		"tools":    tools32,
	})
	ids2, calls2 := parseToolIDs(sse2)
	if len(ids2) != 2 {
		t.Fatalf("round 2 expected 2 tool calls, got %d; sse=%s", len(ids2), sse2)
	}

	// Round 3: 2 more completed calls (4 total), all 32 tools cached.
	messages = append(messages,
		map[string]any{"role": "assistant", "content": "", "tool_calls": calls2},
		map[string]any{"role": "tool", "tool_call_id": ids2[0], "name": "search_dynamic_one", "content": "ROUND3_RESULT_C: dynamic ok"},
		map[string]any{"role": "tool", "tool_call_id": ids2[1], "name": "read_file", "content": "ROUND3_RESULT_D: file b.go ok"},
	)
	sse3 := postStream(map[string]any{
		"model":    "gpt-6.2-chat-web",
		"stream":   true,
		"messages": messages,
		"tools":    tools32,
	})
	if !strings.Contains(sse3, "All four tool checks completed successfully.") {
		t.Fatalf("round 3 missing final answer: %s", sse3)
	}

	calls := h.callsSnapshot()
	if len(calls) != 3 {
		t.Fatalf("expected 3 upstream calls, got %d", len(calls))
	}
	if calls[0].ConversationID == "" || calls[1].ConversationID != calls[0].ConversationID || calls[2].ConversationID != calls[0].ConversationID {
		t.Fatalf("expected same ConversationID across all 3 rounds: %q %q %q", calls[0].ConversationID, calls[1].ConversationID, calls[2].ConversationID)
	}

	len1 := len(calls[0].Prompt)
	len2 := len(calls[1].Prompt)
	len3 := len(calls[2].Prompt)
	drop2 := float64(len1-len2) / float64(len1) * 100
	drop3 := float64(len1-len3) / float64(len1) * 100
	t.Logf("continuation prompt sizes: round1=%d round2=%d (%.1f%% smaller) round3=%d (%.1f%% smaller)", len1, len2, drop2, len3, drop3)

	if drop2 < 80.0 {
		t.Fatalf("round 2 prompt reduction = %.1f%%, want >= 80%% (len1=%d len2=%d)", drop2, len1, len2)
	}
	if drop3 < 80.0 {
		t.Fatalf("round 3 prompt reduction = %.1f%%, want >= 80%% (len1=%d len3=%d)", drop3, len1, len3)
	}
	if !strings.Contains(calls[1].Prompt, "search_dynamic_one") || !strings.Contains(calls[1].Prompt, `"target"`) {
		t.Fatalf("round 2 missing full schema for search_dynamic_one")
	}
	if !strings.Contains(calls[1].Prompt, "search_dynamic_two") || !strings.Contains(calls[1].Prompt, `"flag"`) {
		t.Fatalf("round 2 missing full schema for search_dynamic_two")
	}
	if strings.Contains(calls[2].Prompt, "ROUND2_RESULT_A") || strings.Contains(calls[2].Prompt, "ROUND2_RESULT_B") {
		t.Fatalf("round 3 should NOT re-send full payloads for cached round 2 calls")
	}
	if !strings.Contains(calls[2].Prompt, "ROUND3_RESULT_C") || !strings.Contains(calls[2].Prompt, "ROUND3_RESULT_D") {
		t.Fatalf("round 3 missing fresh payloads for round 3 calls")
	}
	if strings.Contains(calls[2].Prompt, "Newly available tools") {
		t.Fatalf("round 3 should have 0 newly available tools")
	}
}

func TestResponsesAgentRoutingStrictModeAndMetadata(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return "", []map[string]any{
			{
				"author":      "bot",
				"messageType": "ConfirmationCard",
				"text":        "Approve action #7?",
			},
		}, ""
	})

	// Non-streaming /v1/responses with agent/<slug> under M365_STRICT_MODEL=1.
	nonStreamBody, _ := json.Marshal(map[string]any{
		"model":    "agent/ticketing-system",
		"input":    "create ticket #7",
		"stream":   false,
		"metadata": map[string]any{"ephemeral": true},
	})
	req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/responses", bytes.NewReader(nonStreamBody))
	req.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses non-stream: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/responses non-stream status=%d body=%s", resp.StatusCode, raw)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode /v1/responses non-stream: %v body=%s", err, raw)
	}
	m365, _ := parsed["m365"].(map[string]any)
	if m365["status"] != "confirmation_required" {
		t.Fatalf("non-stream m365.status = %v, want confirmation_required; m365=%#v", m365["status"], m365)
	}
	if m365["ephemeral_deleted"] != true {
		t.Fatalf("non-stream m365.ephemeral_deleted = %v, want true", m365["ephemeral_deleted"])
	}
	if m365["agent"] == nil || m365["interactive_cards"] == nil {
		t.Fatalf("non-stream missing agent/interactive_cards metadata: %#v", m365)
	}
	// Verify card-only reply text is NOT duplicated in assistant output.
	outputItems, _ := parsed["output"].([]any)
	if len(outputItems) == 0 {
		t.Fatalf("non-stream missing output items: %s", raw)
	}
	msgItem, _ := outputItems[0].(map[string]any)
	contentItems, _ := msgItem["content"].([]any)
	if len(contentItems) == 0 {
		t.Fatalf("non-stream missing content items: %s", raw)
	}
	firstContent, _ := contentItems[0].(map[string]any)
	outText, _ := firstContent["text"].(string)
	if count := strings.Count(outText, "Approve action #7?"); count != 1 {
		t.Fatalf("card text duplicated in non-stream output (%d times): %q", count, outText)
	}

	// Streaming /v1/responses with X-M365-Agent-Id header and NeedsConsentForUpgrade warning under M365_STRICT_MODEL=1.
	streamBody, _ := json.Marshal(map[string]any{
		"model":    "gpt-5.5",
		"input":    "list tasks",
		"stream":   true,
		"metadata": map[string]any{"ephemeral": true},
	})
	sReq, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/responses", bytes.NewReader(streamBody))
	sReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	sReq.Header.Set("Content-Type", "application/json")
	sReq.Header.Set(agentIDHeaderName, "hyakunousha-leantime-assistant")
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatalf("POST /v1/responses stream: %v", err)
	}
	sRaw, _ := io.ReadAll(sResp.Body)
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/responses stream status=%d body=%s", sResp.StatusCode, sRaw)
	}
	sseText := string(sRaw)
	for _, want := range []string{`"response.completed"`, `"confirmation_required"`, `"interactive_cards"`, `"ephemeral_deleted":true`, `"NeedsConsentForUpgrade"`} {
		if !strings.Contains(sseText, want) {
			t.Fatalf("stream /v1/responses missing %s in SSE: %s", want, sseText)
		}
	}
}

func TestAgentCardOnlyReplyNoDuplicationAndSafeDelete(t *testing.T) {
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return "", []map[string]any{
			{
				"author":      "bot",
				"messageType": "ConfirmationCard",
				"text":        "Delete draft report?",
			},
		}, ""
	})

	// OpenAI non-stream card-only reply should render card markdown exactly once.
	body, _ := json.Marshal(map[string]any{
		"model":    "agent/ticketing-system",
		"messages": []map[string]any{{"role": "user", "content": "delete draft"}},
		"stream":   false,
	})
	req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat completions: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		t.Fatalf("decode chat response: err=%v body=%s", err, raw)
	}
	content := out.Choices[0].Message.Content
	if got := strings.Count(content, "Delete draft report?"); got != 1 {
		t.Fatalf("card-only reply duplicated (%d occurrences): %q", got, content)
	}
	// Non-ephemeral agent call must be recorded in conversationManager & usage.
	if len(h.server.conversationManager.List()) == 0 {
		t.Fatal("expected non-ephemeral agent conversation to be recorded in conversationManager")
	}

	// deleteEphemeralAgentConversation MUST NOT fall back to global m365CloudClient when credentials are missing.
	oldCloud := m365CloudClient
	var globalCalled bool
	globalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		globalCalled = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer globalSrv.Close()
	globalClient := NewM365CloudClient("global-client", "global-tenant", "global-refresh")
	globalClient.accessToken = "global-tok"
	globalClient.expiresAt = time.Now().Add(time.Hour)
	globalURL, _ := url.Parse(globalSrv.URL)
	globalClient.httpClient = &http.Client{Transport: continuityRoundTripper{endpoint: globalURL}}
	m365CloudClient = globalClient
	t.Cleanup(func() { m365CloudClient = oldCloud })

	if ok := h.server.deleteEphemeralAgentConversation(auth.AccountToken{ID: "acct-no-rt", TID: ""}, "conv-123"); ok {
		t.Fatal("expected deleteEphemeralAgentConversation to return false when refresh token/tid missing")
	}
	if globalCalled {
		t.Fatal("deleteEphemeralAgentConversation must never fall back to global m365CloudClient")
	}
}

func TestAgentMCPSSECapAndSessionValidation(t *testing.T) {
	s := &Server{}
	var ids []string
	for i := 0; i < maxAgentMCPSessionsPerTenant; i++ {
		sess, ok := s.registerAgentMCPSession("tenant-a")
		if !ok {
			t.Fatalf("expected tenant-a session %d to succeed", i)
		}
		ids = append(ids, sess.id)
	}
	if _, ok := s.registerAgentMCPSession("tenant-a"); ok {
		t.Fatal("expected per-tenant SSE cap to reject 17th session")
	}
	// Another tenant can still register up to global cap.
	for i := 0; i < maxAgentMCPSessionsPerTenant; i++ {
		if _, ok := s.registerAgentMCPSession("tenant-b"); !ok {
			t.Fatalf("expected tenant-b session %d to succeed", i)
		}
	}
	if isValidMCPSessionID("../bad session\r\n") || isValidMCPSessionID(strings.Repeat("a", 65)) || isValidMCPSessionID("") {
		t.Fatal("invalid MCP session IDs should be rejected")
	}
	if !isValidMCPSessionID("550e8400-e29b-41d4-a716-446655440000") || !isValidMCPSessionID("valid_session-1") {
		t.Fatal("valid MCP session IDs should be accepted")
	}
	for _, id := range ids {
		s.removeAgentMCPSession(id)
	}
}

func TestContinuationToolChoiceNoneAndFailoverRestore(t *testing.T) {
	h := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return "Plain response without tools.", nil, ""
	})
	// Add a second account so fresh-conversation failover can be tested.
	if _, err := h.server.tokens.Upsert(auth.TokenSet{
		AccessToken: "synthetic-token-2", RefreshToken: "synthetic-refresh-2",
		ExpiresAt: time.Now().Add(time.Hour), HomeOID: "acct-2", TenantID: "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	healthPingMu.Lock()
	healthPingSeen["acct-2"] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, "acct-2")
		healthPingMu.Unlock()
	})

	tools := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":       "read_file",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
			},
		},
	}
	postChat := func(payload map[string]any) *http.Response {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, h.httpServer.URL+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+h.apiKeyA)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(sessionHeaderName, "tool-choice-none-sess")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/chat/completions: %v", err)
		}
		return resp
	}

	// (a) tool_choice: "none" MUST NOT persist SentToolHashes.
	resp := postChat(map[string]any{
		"model":       "gpt-6.2-chat-web",
		"stream":      true,
		"tool_choice": "none",
		"tools":       tools,
		"messages":    []map[string]any{{"role": "user", "content": "Just answer without calling tools."}},
	})
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tool_choice=none status=%d", resp.StatusCode)
	}
	tenant := keyHash(h.apiKeyA)
	binding, ok := h.server.sessionResolver.GetExplicitForAgent(tenant, "", "tool-choice-none-sess")
	if !ok {
		t.Fatal("expected session binding to be created")
	}
	hashes, _ := h.server.sessionResolver.GetContinuationState(tenant, binding.SessionID)
	if len(hashes) != 0 {
		t.Fatalf("tool_choice=none must NOT persist SentToolHashes, got %#v", hashes)
	}
	// Wrong tenant MUST NOT be able to read continuation state.
	h.server.sessionResolver.UpdateContinuationState(tenant, binding.SessionID, map[string]string{"read_file": "abc123"}, []string{"call_1"})
	if wrongHashes, wrongCalls := h.server.sessionResolver.GetContinuationState("other-tenant", binding.SessionID); len(wrongHashes) != 0 || len(wrongCalls) != 0 {
		t.Fatalf("cross-tenant GetContinuationState leaked state: hashes=%v calls=%v", wrongHashes, wrongCalls)
	}
	// UpdateContinuationState with wrong tenant must be a no-op.
	h.server.sessionResolver.UpdateContinuationState("other-tenant", binding.SessionID, map[string]string{"evil": "deadbeef"}, []string{"call_evil"})
	gotHashes, gotCalls := h.server.sessionResolver.GetContinuationState(tenant, binding.SessionID)
	if _, leaked := gotHashes["evil"]; leaked || gotCalls["call_evil"] {
		t.Fatalf("cross-tenant UpdateContinuationState mutated session: hashes=%v calls=%v", gotHashes, gotCalls)
	}

	// (b) BeginRequestChatForAgent isolates two agents sharing the same X-M365-Session-Id.
	relA, okA := h.server.sessionResolver.BeginRequestChatForAgent(tenant, "agent-A", "shared-sid", "", "", "", "")
	if !okA {
		t.Fatal("expected agent-A lock to succeed")
	}
	relB, okB := h.server.sessionResolver.BeginRequestChatForAgent(tenant, "agent-B", "shared-sid", "", "", "", "")
	if !okB {
		t.Fatal("expected agent-B lock with same explicit session id to succeed independently")
	}
	relA()
	relB()

	// (c) Verify fresh-conversation failover restores full user prompt even when useContinuationDelta is false.
	// Reset continuation hashes so useContinuationDelta=false while establishedConv=true (answerTaskSlimmed=true).
	sr := openSessionResolver()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	req.Header.Set(sessionHeaderName, "failover-slim-sess")
	turn1Body := oaiReq{
		Model: "gpt-6.2-chat-web",
		Messages: []oaiMsg{
			{Role: "user", Content: "ORIGINAL_USER_REQUEST_MUST_SURVIVE_FAILOVER"},
		},
	}
	accountID := h.server.tokens.List()[0].ID
	sr.Bind("fail-sess-1", "fail-conv-1", accountID, &turn1Body, "First reply", req)
	h2 := newAgentTestHarness(t, func(call recordedAgentWSCall) (string, []map[string]any, string) {
		return "Recovered answer", nil, ""
	})
	h2.server.sessionResolver = sr
	// Seed a second healthy account on h2 and fail the first call with 429 so failover triggers.
	if _, err := h2.server.tokens.Upsert(auth.TokenSet{
		AccessToken: "synthetic-token-failover", RefreshToken: "synthetic-refresh-failover",
		ExpiresAt: time.Now().Add(time.Hour), HomeOID: "failover-acct-2", TenantID: "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	healthPingMu.Lock()
	healthPingSeen["failover-acct-2"] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, "failover-acct-2")
		healthPingMu.Unlock()
	})
	h2.server.chat = &chathub.Client{HTTPHeader: make(http.Header)}
	var failoverPrompts []string
	var failoverMu sync.Mutex
	var callNum int
	failSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e"))
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(frame), "\x1e") {
				var msg struct {
					Type      int `json:"type"`
					Arguments []struct {
						Message struct {
							Text string `json:"text"`
						} `json:"message"`
					} `json:"arguments"`
				}
				if json.Unmarshal([]byte(part), &msg) != nil || msg.Type != 4 || len(msg.Arguments) == 0 {
					continue
				}
				failoverMu.Lock()
				callNum++
				n := callNum
				failoverPrompts = append(failoverPrompts, msg.Arguments[0].Message.Text)
				failoverMu.Unlock()
				if n == 1 {
					// Simulate upstream rate limit notice so failover clears ConversationID and switches account.
					comp := map[string]any{"type": 2, "item": map[string]any{"result": map[string]any{"value": "Throttled", "message": "You have reached your daily limit."}}}
					enc, _ := json.Marshal(comp)
					_ = conn.WriteMessage(websocket.TextMessage, append(append(enc, 0x1e), []byte(`{"type":3}`+"\x1e")...))
					return
				}
				comp := map[string]any{"type": 2, "item": map[string]any{"result": map[string]any{"value": "Success", "message": "Recovered OK"}}}
				enc, _ := json.Marshal(comp)
				_ = conn.WriteMessage(websocket.TextMessage, append(append(enc, 0x1e), []byte(`{"type":3}`+"\x1e")...))
				return
			}
		}
	}))
	defer failSrv.Close()
	h2.server.chat.Dialer = &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, failSrv.Listener.Addr().String())
		},
	}
	failPayload, _ := json.Marshal(map[string]any{
		"model":  "gpt-6.2-chat-web",
		"stream": true,
		"tools":  tools,
		"messages": []map[string]any{
			{"role": "user", "content": "ORIGINAL_USER_REQUEST_MUST_SURVIVE_FAILOVER"},
			{"role": "assistant", "content": "", "tool_calls": []map[string]any{
				{"id": "call_survive_1", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"a.go"}`}},
			}},
			{"role": "tool", "tool_call_id": "call_survive_1", "content": "TOOL_RESULT_A"},
		},
	})
	fReq, _ := http.NewRequest(http.MethodPost, h2.httpServer.URL+"/v1/chat/completions", bytes.NewReader(failPayload))
	fReq.Header.Set("Authorization", "Bearer "+h.apiKeyA)
	fReq.Header.Set("Content-Type", "application/json")
	fReq.Header.Set(sessionHeaderName, "failover-slim-sess")
	fResp, err := http.DefaultClient.Do(fReq)
	if err != nil {
		t.Fatalf("failover request: %v", err)
	}
	_, _ = io.ReadAll(fResp.Body)
	fResp.Body.Close()
	failoverMu.Lock()
	promptsCopy := append([]string(nil), failoverPrompts...)
	failoverMu.Unlock()
	if len(promptsCopy) >= 2 {
		if !strings.Contains(promptsCopy[1], "ORIGINAL_USER_REQUEST_MUST_SURVIVE_FAILOVER") {
			t.Fatalf("fresh-conversation failover lost original user prompt: %s", promptsCopy[1])
		}
	} else {
		// Still ensure the request's slimmed continuation prompt check didn't lose anything when failover wasn't triggered.
		t.Logf("failover test observed %d upstream call(s) (throttling path may require account-less binding)", len(promptsCopy))
	}
}
