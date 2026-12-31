package chathub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestBuildWSURLForRequestAgents(t *testing.T) {
	acc := Account{AccessToken: "tok-1", OID: "oid-user", TID: "tid-tenant"}
	customEngine := &AgentTarget{
		ID:            "P_ticketing-123",
		Source:        "", // defaults to MOS3
		Type:          "CustomEngineCopilot",
		CompliantName: "TicketingSystem",
	}
	researcher := &AgentTarget{
		ID:            "agent-abc.dr_work",
		Source:        "MOS3",
		Type:          "DeclarativeCopilot",
		CompliantName: "ResearcherAgent",
	}
	analyst := &AgentTarget{
		ID:            "agent-xyz.diceberry",
		Source:        "MOS3",
		Type:          "DeclarativeCopilot",
		CompliantName: "AnalystAgent",
	}

	tests := []struct {
		name         string
		req          Request
		wantLic      string
		wantGPTID    string
		wantRawGPT   string
		wantRouting  string
		wantVariants []string
		banVariants  []string
	}{
		{
			name: "CustomEngineCopilot defaults source MOS3 and forces standard Chathub even with WorkIQ",
			req: Request{
				SessionID:      "sid-1",
				ConversationID: "cid-1",
				LicenseType:    "Starter",
				FeatureFlags:   FeatureFlags{WorkIQ: true},
				Agent:          customEngine,
			},
			wantLic:     "Premium",
			wantGPTID:   "P_ticketing-123@MOS3",
			wantRawGPT:  "gptId=P_ticketing-123%40MOS3",
			wantRouting: "oid-user",
			wantVariants: []string{
				"feature.EnableHandoffBannerConversationFiltering",
				"feature.EnableConfirmationDialogEnhancedUXForFCC",
				"feature.EnableAlwaysAllowForFCCConsequentialActions",
				"feature.EnableInlineAuthForFCCInMainline",
				"feature.returnNetworkInfoChatHub",
			},
			banVariants: []string{
				"feature.enableanalystwithasync",
				"feature.EnableResearcherClientPreferencesInGptContextIntializer",
			},
		},
		{
			name: "Researcher appends researcher variants and preserves custom license",
			req: Request{
				SessionID:      "sid-2",
				ConversationID: "cid-2",
				LicenseType:    "Enterprise",
				Agent:          researcher,
			},
			wantLic:     "Enterprise",
			wantGPTID:   "agent-abc.dr_work@MOS3",
			wantRawGPT:  "gptId=agent-abc.dr_work%40MOS3",
			wantRouting: "oid-user",
			wantVariants: []string{
				"feature.analyst_agent_parity",
				"feature.EnableResearcherClientPreferencesInGptContextIntializer",
				"feature.EnableOutputFormatsCapabilityList",
				"EnableSideloadedMosConnectors",
				"feature.EnableReportOutputControl",
				"feature.IsReconnectReplayEnabled",
			},
			banVariants: []string{
				"feature.enableanalystwithasync",
			},
		},
		{
			name: "Analyst appends analyst variants and upgrades Free to Premium",
			req: Request{
				SessionID:      "sid-3",
				ConversationID: "cid-3",
				LicenseType:    "Free",
				Agent:          analyst,
			},
			wantLic:     "Premium",
			wantGPTID:   "agent-xyz.diceberry@MOS3",
			wantRawGPT:  "gptId=agent-xyz.diceberry%40MOS3",
			wantRouting: "oid-user",
			wantVariants: []string{
				"feature.analyst_agent_parity",
				"feature.EnableWebFluxV3",
				"feature.enableanalystwithasync",
			},
			banVariants: []string{
				"feature.EnableResearcherClientPreferencesInGptContextIntializer",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := BuildWSURLForRequest(acc, tc.req, "req-1")
			if err != nil {
				t.Fatalf("BuildWSURLForRequest: %v", err)
			}
			if !strings.Contains(raw, "/m365Copilot/Chathub/oid-user@tid-tenant?") {
				t.Fatalf("expected standard Chathub path, got %s", raw)
			}
			if strings.Contains(strings.ToLower(raw), "/streamhub/") {
				t.Fatalf("agent URL must not use StreamHub: %s", raw)
			}
			if !strings.Contains(raw, tc.wantRawGPT) {
				t.Fatalf("expected raw query %q in %s", tc.wantRawGPT, raw)
			}
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			q := u.Query()
			if q.Get("agent") != "Agent" {
				t.Fatalf("agent=%q, want Agent", q.Get("agent"))
			}
			if q.Get("scenario") != "officeweb" {
				t.Fatalf("scenario=%q, want officeweb", q.Get("scenario"))
			}
			if q.Get("licenseType") != tc.wantLic {
				t.Fatalf("licenseType=%q, want %q", q.Get("licenseType"), tc.wantLic)
			}
			if q.Get("gptId") != tc.wantGPTID {
				t.Fatalf("gptId=%q, want %q", q.Get("gptId"), tc.wantGPTID)
			}
			if q.Get("XRoutingParameterSessionKey") != tc.wantRouting {
				t.Fatalf("XRoutingParameterSessionKey=%q, want %q", q.Get("XRoutingParameterSessionKey"), tc.wantRouting)
			}
			gotVariants := strings.Split(q.Get("variants"), ",")
			for _, v := range tc.wantVariants {
				if !slices.Contains(gotVariants, v) {
					t.Errorf("variants missing %q", v)
				}
			}
			for _, v := range tc.banVariants {
				if slices.Contains(gotVariants, v) {
					t.Errorf("variants unexpectedly contains %q", v)
				}
			}
		})
	}

	// Empty OID falls back to requestID for XRoutingParameterSessionKey.
	noOID := Account{AccessToken: "tok", TID: "tid"}
	raw, err := BuildWSURLForRequest(noOID, Request{Agent: customEngine}, "req-fallback")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if got := u.Query().Get("XRoutingParameterSessionKey"); got != "req-fallback" {
		t.Fatalf("empty OID routing key = %q, want req-fallback", got)
	}
}

func TestAgentHeadersAndConnPoolIsolation(t *testing.T) {
	acc := Account{AccessToken: "tok", OID: "oid", TID: "tid"}
	bizURL, _ := BuildWSURLForRequest(acc, Request{SessionID: "s1", ConversationID: "c1"}, "r1")
	ticketURL, _ := BuildWSURLForRequest(acc, Request{
		SessionID: "s2", ConversationID: "c2",
		Agent: &AgentTarget{ID: "ticketing", Source: "MOS3", Type: "CustomEngineCopilot"},
	}, "r2")
	analystURL, _ := BuildWSURLForRequest(acc, Request{
		SessionID: "s3", ConversationID: "c3",
		Agent: &AgentTarget{ID: "a.diceberry", Source: "MOS3", CompliantName: "AnalystAgent"},
	}, "r3")

	base := http.Header{"Origin": []string{"https://m365.cloud.microsoft"}}
	bizHdr := dialHeadersForURL(base, bizURL)
	if bizHdr.Get("Origin") != "https://m365.cloud.microsoft" {
		t.Fatalf("bizchat Origin=%q", bizHdr.Get("Origin"))
	}
	for name, u := range map[string]string{"ticketing": ticketURL, "analyst": analystURL} {
		if !isAgentWSURL(u) {
			t.Fatalf("%s URL not recognized as agent URL", name)
		}
		h := dialHeadersForURL(base, u)
		if h.Get("Origin") != "https://copilot.cloud.microsoft" || h.Get("Referer") != "https://copilot.cloud.microsoft/" {
			t.Fatalf("%s headers Origin=%q Referer=%q", name, h.Get("Origin"), h.Get("Referer"))
		}
	}

	p := NewConnPool(&websocket.Dialer{}, base)
	defer p.Close()

	kBiz := p.keyForURL("oid", "tid", bizURL)
	kTicket := p.keyForURL("oid", "tid", ticketURL)
	kAnalyst := p.keyForURL("oid", "tid", analystURL)

	if kBiz == kTicket || kBiz == kAnalyst || kTicket == kAnalyst {
		t.Fatalf("pool keys collided: biz=%q ticket=%q analyst=%q", kBiz, kTicket, kAnalyst)
	}
	if !strings.Contains(kTicket, "|gpt=ticketing@MOS3") {
		t.Fatalf("ticket key missing gptId: %q", kTicket)
	}
	if !strings.Contains(kAnalyst, "|gpt=a.diceberry@MOS3") {
		t.Fatalf("analyst key missing gptId: %q", kAnalyst)
	}

	// Verify gptId alone produces a non-empty profile key.
	gptOnly := "wss://substrate.office.com/m365Copilot/Chathub/oid@tid?gptId=only%40MOS3"
	if pk := wsPoolProfileKey(gptOnly); pk == "" || !strings.Contains(pk, "|gpt=only@MOS3") {
		t.Fatalf("wsPoolProfileKey(gptOnly) = %q", pk)
	}
	if !isAgentWSURL(gptOnly) {
		t.Fatal("gptId-only URL must be recognized as agent URL")
	}
}

func TestChatPayloadAgentVariants(t *testing.T) {
	extractArg := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		parts := strings.Split(raw, rs)
		var frame map[string]any
		if err := json.Unmarshal([]byte(parts[0]), &frame); err != nil {
			t.Fatal(err)
		}
		args, _ := frame["arguments"].([]any)
		return args[0].(map[string]any)
	}
	toStrings := func(raw any) []string {
		arr, _ := raw.([]any)
		out := make([]string, 0, len(arr))
		for _, v := range arr {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}

	// 1. CustomEngineCopilot with verbatim GPTIdentifier
	origGPT := map[string]any{
		"id":      "ticket-id",
		"source":  "MOS3",
		"version": "1.0.4",
		"extra":   map[string]any{"flag": true},
	}
	ceArg := extractArg(t, chatPayload(Request{
		Text:      "create ticket",
		SessionID: "s1",
		Agent: &AgentTarget{
			ID:            "ticket-id",
			Source:        "MOS3",
			Type:          "CustomEngineCopilot",
			GPTIdentifier: origGPT,
		},
	}, "req-ce", true))
	// Mutate caller map to verify clone isolation.
	origGPT["extra"].(map[string]any)["flag"] = false

	tlg := ceArg["threadLevelGptId"].(map[string]any)
	if tlg["id"] != "ticket-id" || tlg["source"] != "MOS3" {
		t.Fatalf("threadLevelGptId = %#v", tlg)
	}
	gpts := ceArg["gpts"].([]any)
	if len(gpts) != 1 {
		t.Fatalf("gpts len = %d", len(gpts))
	}
	gptObj := gpts[0].(map[string]any)
	if gptObj["version"] != "1.0.4" || gptObj["extra"].(map[string]any)["flag"] != true {
		t.Fatalf("gptObj did not preserve cloned GPTIdentifier: %#v", gptObj)
	}
	if _, exists := ceArg["plugins"]; exists {
		t.Fatalf("CustomEngineCopilot without EnableWebSearch must omit plugins, got %#v", ceArg["plugins"])
	}
	if ceArg["tone"] != defaultTone {
		t.Fatalf("tone = %v, want %s", ceArg["tone"], defaultTone)
	}
	ceOpts := toStrings(ceArg["optionsSets"])
	if len(ceOpts) != 44 {
		t.Fatalf("agent optionsSets len = %d, want 44", len(ceOpts))
	}
	for _, want := range []string{"at_mention_plugins_enable", "enable_confirmation_interstitial", "pages_citations", "pages_citations_multiturn"} {
		if !slices.Contains(ceOpts, want) {
			t.Errorf("agent optionsSets missing %q", want)
		}
	}
	if slices.Contains(ceOpts, "enable_enterprisedeepleo_improved_networking") {
		t.Error("non-analyst optionsSets must not contain enable_enterprisedeepleo_improved_networking")
	}
	allowed := toStrings(ceArg["allowedMessageTypes"])
	for _, want := range []string{"BillingInfo", "CompleteExtension", "TriggerExtension", "PromotedCapabilities", "NetworkInfo"} {
		if !slices.Contains(allowed, want) {
			t.Errorf("agent allowedMessageTypes missing %q", want)
		}
	}
	msg := ceArg["message"].(map[string]any)
	fc := toStrings(msg["connectedFederatedConnections"])
	if len(fc) != 1 || fc[0] != "dummyId" {
		t.Fatalf("connectedFederatedConnections = %v, want [dummyId]", fc)
	}

	// 2. Researcher without EnableWebSearch omits plugins and tone
	resArg := extractArg(t, chatPayload(Request{
		Text:      "research topic",
		Tone:      "Magic",
		SessionID: "s2",
		Agent: &AgentTarget{
			ID:            "res.dr_work",
			Version:       "2.0",
			CompliantName: "ResearcherAgent",
		},
	}, "req-res", true))
	if _, exists := resArg["plugins"]; exists {
		t.Fatalf("Researcher without EnableWebSearch must omit plugins, got %#v", resArg["plugins"])
	}
	if _, exists := resArg["tone"]; exists {
		t.Fatalf("Researcher must omit tone, got %#v", resArg["tone"])
	}
	resGpt := resArg["gpts"].([]any)[0].(map[string]any)
	if resGpt["id"] != "res.dr_work" || resGpt["source"] != "MOS3" || resGpt["version"] != "2.0" {
		t.Fatalf("researcher gpts[0] = %#v", resGpt)
	}

	// 3. Analyst appends networking optionsSet and includes BingWebSearch plugin
	anaArg := extractArg(t, chatPayload(Request{
		Text:      "analyze csv",
		SessionID: "s3",
		Agent: &AgentTarget{
			ID:            "ana.diceberry",
			Source:        "MOS3",
			CompliantName: "AnalystAgent",
		},
	}, "req-ana", true))
	anaOpts := toStrings(anaArg["optionsSets"])
	if len(anaOpts) != 45 || !slices.Contains(anaOpts, "enable_enterprisedeepleo_improved_networking") {
		t.Fatalf("analyst optionsSets len=%d, missing networking flag", len(anaOpts))
	}
	plugins, ok := anaArg["plugins"].([]any)
	if !ok || len(plugins) != 1 {
		t.Fatalf("analyst plugins = %#v, want [BingWebSearch]", anaArg["plugins"])
	}
	if p0 := plugins[0].(map[string]any); p0["Id"] != "BingWebSearch" || p0["Source"] != "BuiltIn" {
		t.Fatalf("analyst plugin = %#v", p0)
	}

	// 4. DeclarativeCopilot with EnableWebSearch=true & DisableWebSearch=false includes BingWebSearch
	dcArg := extractArg(t, chatPayload(Request{
		Text:      "find docs",
		SessionID: "s4",
		Agent: &AgentTarget{
			ID:              "decl-1",
			Type:            "DeclarativeCopilot",
			EnableWebSearch: true,
		},
	}, "req-dc", true))
	if _, ok := dcArg["plugins"].([]any); !ok {
		t.Fatalf("DeclarativeCopilot with EnableWebSearch must include plugins")
	}

	// 5. DisableWebSearch=true suppresses BingWebSearch even if EnableWebSearch=true
	dcOffArg := extractArg(t, chatPayload(Request{
		Text:             "find docs",
		SessionID:        "s5",
		DisableWebSearch: true,
		Agent: &AgentTarget{
			ID:              "decl-1",
			Type:            "DeclarativeCopilot",
			EnableWebSearch: true,
		},
	}, "req-dc-off", true))
	if _, exists := dcOffArg["plugins"]; exists {
		t.Fatalf("DisableWebSearch=true must omit plugins, got %#v", dcOffArg["plugins"])
	}
}

func TestEndToEndCustomEngineCopilotReply(t *testing.T) {
	var seenOrigin, seenGPT string
	var seenThreadGPT map[string]any
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	captureSrv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { _ = conn.Close() })
	captureSrv.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenOrigin = r.Header.Get("Origin")
		seenGPT = r.URL.Query().Get("gptId")
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			s := string(msg)
			if strings.Contains(s, `"protocol":"json"`) {
				_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
				continue
			}
			if strings.Contains(s, `"type":6`) {
				continue
			}
			for _, part := range strings.Split(s, rs) {
				var frame map[string]any
				if json.Unmarshal([]byte(part), &frame) == nil && frame["target"] == "chat" {
					arg := frame["arguments"].([]any)[0].(map[string]any)
					seenThreadGPT, _ = arg["threadLevelGptId"].(map[string]any)
				}
			}
			reply := `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","contentOrigin":"CustomEngineCopilot","text":"Ticket #4021 created successfully."}]}]}` + rs +
				`{"type":2,"item":{"result":{"value":"Success","message":"Ticket #4021 created successfully."}}}` + rs +
				`{"type":3}` + rs
			_ = conn.WriteMessage(websocket.TextMessage, []byte(reply))
			drain(conn)
			return
		}
	})

	c := newTestClient(t, captureSrv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := c.ChatWithEvents(ctx, testAccount, Request{
		Text: "open a ticket",
		Agent: &AgentTarget{
			ID:            "P_ticketing",
			Source:        "MOS3",
			Type:          "CustomEngineCopilot",
			CompliantName: "TicketingSystem",
		},
		FeatureFlags: FeatureFlags{WorkIQ: true}, // must still route to standard Chathub
	}, nil)
	if err != nil {
		t.Fatalf("ChatWithEvents: %v", err)
	}
	if res.Text != "Ticket #4021 created successfully." {
		t.Fatalf("res.Text = %q", res.Text)
	}
	if seenOrigin != "https://copilot.cloud.microsoft" {
		t.Fatalf("dial Origin = %q, want https://copilot.cloud.microsoft", seenOrigin)
	}
	if seenGPT != "P_ticketing@MOS3" {
		t.Fatalf("dial gptId = %q, want P_ticketing@MOS3", seenGPT)
	}
	if seenThreadGPT["id"] != "P_ticketing" || seenThreadGPT["source"] != "MOS3" {
		t.Fatalf("threadLevelGptId = %#v", seenThreadGPT)
	}
}

func TestEndToEndCardOnlyTurnExtractionAndDedup(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { _ = conn.Close() })
	srv.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serveAny(conn, nil, func(conn *websocket.Conn) {
			confirmMsg := `{"author":"bot","messageType":"ConfirmationCard","accessToken":"secret-should-strip","adaptiveCards":[{"type":"AdaptiveCard","body":[{"type":"TextBlock","weight":"Bolder","text":"Confirm ticket update"},{"type":"TextBlock","text":"Close ticket #99?"}],"actions":[{"type":"Action.Submit","title":"Confirm"}]}]}`
			authMsg := `{"author":"bot","messageType":"TriggerPluginAuth","adaptiveCards":[{"type":"AdaptiveCard","body":[{"type":"TextBlock","text":"Sign in to Jira"}],"actions":[{"type":"Action.OpenUrl","title":"Sign in","url":"https://auth.example.com/oauth/start"}]}]}`
			// Send ConfirmationCard and TriggerPluginAuth in type:1 and duplicate both in type:2 item.messages.
			frames := `{"type":1,"target":"update","arguments":[{"messages":[` + confirmMsg + `,` + authMsg + `]}]}` + rs +
				`{"type":2,"item":{"messages":[` + confirmMsg + `,` + authMsg + `],"result":{"value":"Success"}}}` + rs +
				`{"type":3}` + rs
			_ = conn.WriteMessage(websocket.TextMessage, []byte(frames))
			drain(conn)
		})
	})

	c := newTestClient(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := c.ChatWithEvents(ctx, testAccount, Request{
		Text:              "close ticket #99",
		FirstTokenTimeout: 2 * time.Second,
		Agent: &AgentTarget{
			ID:     "P_ticketing",
			Source: "MOS3",
			Type:   "CustomEngineCopilot",
		},
	}, nil)
	if err != nil {
		t.Fatalf("card-only turn must not return error (got %v)", err)
	}
	if len(res.InteractiveCards) != 2 {
		t.Fatalf("got %d interactive cards, want 2 (deduplicated): %#v", len(res.InteractiveCards), res.InteractiveCards)
	}
	confirm := res.InteractiveCards[0]
	if confirm.Kind != "confirmation" || confirm.MessageType != "ConfirmationCard" {
		t.Fatalf("card[0] = %#v", confirm)
	}
	if confirm.Title != "Confirm ticket update" || !strings.Contains(confirm.BodyText, "Close ticket #99?") {
		t.Fatalf("card[0] title/body = %q / %q", confirm.Title, confirm.BodyText)
	}
	if _, leaked := confirm.Raw["accessToken"]; leaked {
		t.Fatalf("sensitive accessToken leaked into card.Raw: %#v", confirm.Raw)
	}

	auth := res.InteractiveCards[1]
	if auth.Kind != "auth" || auth.MessageType != "TriggerPluginAuth" {
		t.Fatalf("card[1] = %#v", auth)
	}
	if auth.AuthURL != "https://auth.example.com/oauth/start" {
		t.Fatalf("card[1].AuthURL = %q", auth.AuthURL)
	}
	if res.Text == "" {
		t.Fatal("expected synthesized fallback text for card-only turn")
	}
	if !strings.Contains(res.Text, "Confirm ticket update") || !strings.Contains(res.Text, "https://auth.example.com/oauth/start") {
		t.Fatalf("unexpected synthesized summary text: %q", res.Text)
	}
}

func TestPlainTextMirrorAdaptiveCardNotDuplicated(t *testing.T) {
	msg := map[string]any{
		"author":      "bot",
		"text":        "Here is your summary.",
		"messageType": "",
		"adaptiveCards": []any{
			map[string]any{
				"type": "AdaptiveCard",
				"body": []any{
					map[string]any{"type": "TextBlock", "text": "Here is your summary."},
				},
			},
		},
	}
	if _, ok := extractInteractiveCard(msg); ok {
		t.Fatal("ordinary text-mirror adaptive card must not be extracted as an InteractiveCard")
	}

	// Same text WITH Action.Submit IS interactive and must be extracted.
	actionMsg := map[string]any{
		"author":      "bot",
		"text":        "Proceed?",
		"messageType": "",
		"adaptiveCards": []any{
			map[string]any{
				"type": "AdaptiveCard",
				"body": []any{
					map[string]any{"type": "TextBlock", "text": "Proceed?"},
				},
				"actions": []any{
					map[string]any{"type": "Action.Submit", "title": "Yes"},
				},
			},
		},
	}
	card, ok := extractInteractiveCard(actionMsg)
	if !ok || card.Kind != "adaptive_card" {
		t.Fatalf("expected adaptive_card extraction for action button card, got ok=%v card=%#v", ok, card)
	}
}

func TestCardSanitizationAndAuthURLSecurity(t *testing.T) {
	fakeJWT := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcDEF123_-xyz"
	msg := map[string]any{
		"author":          "bot",
		"messageType":     "TriggerPluginAuth",
		"text":            "Sign in with " + fakeJWT + " at https://auth.example.com/start?access_token=topsecret&code=12345&state=ok&client_secret=shh&sig=deadbeef&api_key=k1&key=k2",
		"oauthToken":      "drop-me-1",
		"pluginToken":     "drop-me-2",
		"sasToken":        "drop-me-3",
		"bearerToken":     "drop-me-4",
		"x-ms-token":      "drop-me-5",
		"csrfToken":       "drop-me-6",
		"x-ms-sig":        "drop-me-7",
		"sessionKey":      "drop-me-8",
		"vaultRef":        "drop-me-9",
		"api-key":         "drop-me-10",
		"customAssertion": "drop-me-11",
		"designNote":      "keep-me-design",
		"assignedTo":      "keep-me-assigned",
		"nested": []map[string]any{
			{
				"label":      "typed-slice",
				"oauthToken": "drop-typed-slice",
				"note":       "token=" + fakeJWT,
			},
		},
		"authUrl": "javascript:alert(1)",
		"adaptiveCards": []any{
			map[string]any{
				"type": "AdaptiveCard",
				"body": []any{
					map[string]any{"type": "TextBlock", "text": "Continue auth"},
				},
				"actions": []any{
					map[string]any{"type": "Action.OpenUrl", "title": "Bad", "url": "data:text/html,<script>alert(1)</script>"},
					map[string]any{"type": "Action.OpenUrl", "title": "Good", "url": "https://login.example.com/oauth?code=secretcode&tenant=acme&sig=xyz"},
				},
			},
		},
	}

	card, ok := extractInteractiveCard(msg)
	if !ok {
		t.Fatal("expected TriggerPluginAuth card to be extracted")
	}

	// Compound sensitive keys must be stripped (including inside typed slices).
	for _, forbidden := range []string{
		"oauthToken", "pluginToken", "sasToken", "bearerToken", "x-ms-token",
		"csrfToken", "x-ms-sig", "sessionKey", "vaultRef", "api-key", "customAssertion",
	} {
		if _, exists := card.Raw[forbidden]; exists {
			t.Fatalf("sensitive key %q leaked into card.Raw", forbidden)
		}
	}
	// Innocent words containing "sig" substring must remain preserved.
	if card.Raw["designNote"] != "keep-me-design" || card.Raw["assignedTo"] != "keep-me-assigned" {
		t.Fatalf("innocent keys were unexpectedly stripped: %#v", card.Raw)
	}
	nested, ok := card.Raw["nested"].([]any)
	if !ok || len(nested) != 1 {
		t.Fatalf("expected sanitized typed slice, got %#v", card.Raw["nested"])
	}
	nestedMap, _ := nested[0].(map[string]any)
	if _, exists := nestedMap["oauthToken"]; exists {
		t.Fatalf("oauthToken leaked inside []map[string]any: %#v", nestedMap)
	}
	if note, _ := nestedMap["note"].(string); strings.Contains(note, "eyJ") {
		t.Fatalf("JWT leaked inside nested slice note: %q", note)
	}

	// JWT and sensitive query params must be redacted from string fields.
	if strings.Contains(card.BodyText, "eyJ") {
		t.Fatalf("JWT leaked in BodyText: %q", card.BodyText)
	}
	if rawText, _ := card.Raw["text"].(string); strings.Contains(rawText, "eyJ") || strings.Contains(rawText, "topsecret") || strings.Contains(rawText, "shh") || strings.Contains(rawText, "deadbeef") {
		t.Fatalf("secrets leaked in card.Raw[text]: %q", rawText)
	}

	// javascript: and data: must be rejected; safe https URL must be selected and redacted.
	if !strings.HasPrefix(card.AuthURL, "https://login.example.com/oauth?") {
		t.Fatalf("expected safe https AuthURL, got %q", card.AuthURL)
	}
	if strings.Contains(card.AuthURL, "secretcode") || strings.Contains(card.AuthURL, "xyz") {
		t.Fatalf("sensitive query params leaked in AuthURL: %q", card.AuthURL)
	}
	if !strings.Contains(card.AuthURL, "tenant=acme") {
		t.Fatalf("non-sensitive query param missing in AuthURL: %q", card.AuthURL)
	}

	// Deterministic sorted map traversal in extractCardAuthURL.
	nestedURLs := map[string]any{
		"z_link": map[string]any{"url": "https://z.example.com/auth"},
		"a_link": map[string]any{"url": "https://a.example.com/auth"},
		"m_link": map[string]any{"url": "https://m.example.com/auth"},
	}
	for i := 0; i < 20; i++ {
		if got := extractCardAuthURL(nestedURLs); got != "https://a.example.com/auth" {
			t.Fatalf("iteration %d: extractCardAuthURL = %q, want deterministic https://a.example.com/auth", i, got)
		}
	}
}
