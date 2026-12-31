package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
)

const testRefreshNavPanePayload = `{
	"response": {
		"store": {
			"futureSurface": {
				"clientPreferences": {
					"modelSelectorMetadata": {
						"availableModelSelectionOptions": [
							{"id": "Gpt_Test_1", "title": "Test Model 1", "type": "item"}
						]
					}
				}
			},
			"agentList": [
				{
					"gptId": "bizchat-as-gpt-scenario",
					"type": "DeclarativeCopilot",
					"name": "Built-in BizChat"
				},
				{
					"gptId": "cwc-as-gpt-scenario",
					"type": "DeclarativeCopilot",
					"name": "Built-in CWC"
				},
				{
					"type": "CustomEngineCopilot",
					"name": "Missing ID"
				},
				{
					"gptId": "ce-owned-001",
					"type": "CustomEngineCopilot",
					"name": "Ticketing System",
					"displayName": "Ticketing System",
					"description": "Owned ticketing assistant",
					"developerName": "Example Corp IT",
					"isOwner": true,
					"isPinned": true,
					"isHidden": false,
					"acquisitionState": "Acquired",
					"builderName": "Copilot Studio",
					"appKind": "CustomEngine",
					"isStreamHubEligible": true,
					"requiredClientFeatures": ["AdaptiveCards", "FileUpload"],
					"path": "/agents/ticketing",
					"lastUsedTime": "2026-12-01T10:00:00Z",
					"customEngineCopilotMetadata": {
						"schemaName": "cr123_ticketingBot",
						"environment": "Default-00000000-0000-0000-0000-000000000001"
					},
					"gptIdentifier": {
						"id": "ce-owned-001",
						"source": "MOS3",
						"version": "1.2.3",
						"extra": {"nested": "value"}
					}
				},
				{
					"gptId": "ce-shared-002",
					"type": "CustomEngineCopilot",
					"name": "Hyakunousha Leantime Assistant",
					"description": "Shared project assistant",
					"developerName": "Example Team",
					"isOwner": false,
					"acquisitionState": "NeedsConsentForUpgrade",
					"customEngineCopilotMetadata": {
						"schemaName": "cr123_leantime",
						"environmentId": "Env-00000000-0000-0000-0000-000000000002"
					},
					"gptIdentifier": {
						"id": "ce-shared-002",
						"version": "2.0.0"
					}
				},
				{
					"gptId": "P_00000001.dr_work",
					"type": "DeclarativeCopilot",
					"name": "Researcher",
					"displayName": "Researcher",
					"gptIdentifier": {
						"id": "P_00000001.dr_work",
						"source": "MOS3",
						"compliantAgentName": "ResearcherAgent"
					}
				},
				{
					"gptId": "P_00000002.diceberry",
					"type": "DeclarativeCopilot",
					"name": "Analyst",
					"displayName": "Analyst",
					"gptIdentifier": {
						"id": "P_00000002.diceberry",
						"source": "MOS3",
						"compliantAgentName": "AnalystAgent"
					}
				},
				{
					"gptId": "decl-meeting-003",
					"type": "DeclarativeCopilot",
					"name": "Meeting Agenda & Minutes",
					"displayName": "Meeting Agenda & Minutes",
					"gptIdentifier": {
						"id": "decl-meeting-003",
						"source": "MOS3",
						"capabilities": [{"name": "WebSearch"}]
					}
				}
			],
			"copilotPluginList": [
				{
					"gptId": "ce-owned-001",
					"name": "Duplicate Ticketing Plugin",
					"description": "Should not override agentList entry"
				},
				{
					"id": "plugin-ext-009",
					"name": "Jira Connector",
					"displayName": "Jira Connector",
					"developerName": "Example Vendor"
				}
			]
		}
	}
}`

func TestParseAgentListPayload(t *testing.T) {
	var root map[string]any
	if err := json.Unmarshal([]byte(testRefreshNavPanePayload), &root); err != nil {
		t.Fatal(err)
	}
	agents := parseAgentListPayload(root)
	if len(agents) != 6 {
		t.Fatalf("got %d agents, want 6: %+v", len(agents), agents)
	}

	byID := make(map[string]discoveredAgent, len(agents))
	for _, a := range agents {
		byID[a.GPTID] = a
	}

	if _, bad := byID["bizchat-as-gpt-scenario"]; bad {
		t.Fatal("built-in bizchat scenario stub must be ignored")
	}
	if _, bad := byID["cwc-as-gpt-scenario"]; bad {
		t.Fatal("built-in cwc scenario stub must be ignored")
	}

	ticketing, ok := byID["ce-owned-001"]
	if !ok {
		t.Fatal("missing owned CustomEngineCopilot")
	}
	if ticketing.Type != "CustomEngineCopilot" || ticketing.Source != "MOS3" || ticketing.Version != "1.2.3" {
		t.Fatalf("unexpected ticketing core fields: %+v", ticketing)
	}
	if !ticketing.IsOwner || !ticketing.IsPinned || ticketing.IsHidden || !ticketing.IsStreamHubEligible {
		t.Fatalf("unexpected ticketing flags: %+v", ticketing)
	}
	if ticketing.AcquisitionState != "Acquired" || ticketing.BuilderName != "Copilot Studio" || ticketing.AppKind != "CustomEngine" {
		t.Fatalf("unexpected ticketing metadata: %+v", ticketing)
	}
	if ticketing.SchemaName != "cr123_ticketingBot" || ticketing.Environment != "Default-00000000-0000-0000-0000-000000000001" {
		t.Fatalf("unexpected customEngineCopilotMetadata: %+v", ticketing)
	}
	if !slices.Equal(ticketing.RequiredClientFeatures, []string{"AdaptiveCards", "FileUpload"}) {
		t.Fatalf("unexpected requiredClientFeatures: %+v", ticketing.RequiredClientFeatures)
	}
	if ticketing.Description != "Owned ticketing assistant" {
		t.Fatalf("copilotPluginList entry overwrote agentList entry: %+v", ticketing)
	}

	// Verify deep copy of gptIdentifier.
	extra := ticketing.GPTIdentifier["extra"].(map[string]any)
	extra["nested"] = "mutated"
	orig := root["response"].(map[string]any)["store"].(map[string]any)["agentList"].([]any)[3].(map[string]any)["gptIdentifier"].(map[string]any)["extra"].(map[string]any)
	if orig["nested"] != "value" {
		t.Fatal("gptIdentifier was not deep-copied")
	}

	shared, ok := byID["ce-shared-002"]
	if !ok {
		t.Fatal("missing shared CustomEngineCopilot")
	}
	if shared.Source != "MOS3" || shared.AcquisitionState != "NeedsConsentForUpgrade" || shared.DisplayName != "Hyakunousha Leantime Assistant" {
		t.Fatalf("unexpected shared agent: %+v", shared)
	}
	if shared.Environment != "Env-00000000-0000-0000-0000-000000000002" {
		t.Fatalf("environmentId fallback failed: %+v", shared)
	}

	plugin, ok := byID["plugin-ext-009"]
	if !ok || plugin.Type != "CopilotPlugin" || plugin.Source != "MOS3" {
		t.Fatalf("unexpected copilotPluginList entry: %+v", plugin)
	}
}

func TestAgentSlugsPersistenceAndCollisions(t *testing.T) {
	if got := stableAgentSlug("Ticketing System", "id1"); got != "ticketing-system" {
		t.Fatalf("got %q", got)
	}
	if got := stableAgentSlug("Hyakunousha Leantime Assistant", "id2"); got != "hyakunousha-leantime-assistant" {
		t.Fatalf("got %q", got)
	}
	if got := stableAgentSlug("Meeting Agenda & Minutes", "id3"); got != "meeting-agenda-minutes" {
		t.Fatalf("got %q", got)
	}

	settings := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	accounts := []auth.AccountToken{{ID: "acc-1"}}
	fetched := map[string][]discoveredAgent{
		"acc-1": {
			{GPTID: "gpt-a", Type: "CustomEngineCopilot", Name: "Helper Bot", DisplayName: "Helper Bot"},
			{GPTID: "gpt-b", Type: "CustomEngineCopilot", Name: "Helper Bot", DisplayName: "Helper Bot"},
		},
	}
	if _, err := settings.applyDiscoveredAgents(accounts, fetched, 0); err != nil {
		t.Fatal(err)
	}
	snap1 := settings.agentRegistrySnapshot()
	slugA, slugB := snap1.Slugs["gpt-a"], snap1.Slugs["gpt-b"]
	if slugA == "" || slugB == "" || slugA == slugB {
		t.Fatalf("expected distinct non-empty slugs, got %q and %q", slugA, slugB)
	}
	if slugA != "helper-bot" {
		t.Fatalf("expected first deterministic slug helper-bot, got %q", slugA)
	}
	wantSuffix := "-" + shortAgentHash("gpt-b", 6)
	if !strings.HasPrefix(slugB, "helper-bot") || !strings.HasSuffix(slugB, wantSuffix) {
		t.Fatalf("expected collision slug ending with %q, got %q", wantSuffix, slugB)
	}

	// Reload from disk and rename gpt-a: persisted slug must remain stable.
	reloaded := &settingsStore{path: settings.path, v: defaultRuntimeSettings()}
	fetched["acc-1"][0].Name = "Helper Bot Renamed"
	fetched["acc-1"][0].DisplayName = "Helper Bot Renamed"
	if _, err := reloaded.applyDiscoveredAgents(accounts, fetched, 0); err != nil {
		t.Fatal(err)
	}
	snap2 := reloaded.agentRegistrySnapshot()
	if snap2.Slugs["gpt-a"] != slugA || snap2.Slugs["gpt-b"] != slugB {
		t.Fatalf("slugs drifted after reload/rename: %v vs %v", snap2.Slugs, snap1.Slugs)
	}
}

func TestAgentWebSearchAutoDetection(t *testing.T) {
	var root map[string]any
	if err := json.Unmarshal([]byte(testRefreshNavPanePayload), &root); err != nil {
		t.Fatal(err)
	}
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{AccessToken: "tok", RefreshToken: "ref", ExpiresAt: time.Now().Add(time.Hour), HomeOID: "oid-1", TenantID: "tid-1"})
	if err != nil {
		t.Fatal(err)
	}
	settings := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	if _, err := settings.applyDiscoveredAgents([]auth.AccountToken{acc}, map[string][]discoveredAgent{acc.ID: parseAgentListPayload(root)}, 0); err != nil {
		t.Fatal(err)
	}
	srv := &Server{settings: settings, tokens: store}

	cases := map[string]bool{
		"ticketing-system":               false,
		"hyakunousha-leantime-assistant": false,
		"researcher":                     false,
		"analyst":                        true,
		"meeting-agenda-minutes":         true,
	}
	for slug, want := range cases {
		agent, ok := srv.resolveAgent(slug)
		if !ok {
			t.Fatalf("resolveAgent(%q) failed", slug)
		}
		if agent.EnableWebSearch != want {
			t.Fatalf("agent %q EnableWebSearch=%v, want %v", slug, agent.EnableWebSearch, want)
		}
	}
}

func TestAgentAllowDenyManualAndPromotedMCPAgents(t *testing.T) {
	var root map[string]any
	if err := json.Unmarshal([]byte(testRefreshNavPanePayload), &root); err != nil {
		t.Fatal(err)
	}
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{AccessToken: "tok", RefreshToken: "ref", ExpiresAt: time.Now().Add(time.Hour), HomeOID: "oid-1", TenantID: "tid-1"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeSettings()
	cfg.AgentAllowlist = []string{"ticketing-system", "agent/analyst", "ce-shared-002", "Meeting Agenda & Minutes"}
	cfg.AgentDenylist = []string{"hyakunousha leantime assistant"}
	cfg.ManualAgents = []manualAgentConfig{
		{
			Slug:            "fallback-bot",
			Name:            "Fallback Bot",
			GPTID:           "manual-999",
			Description:     "Manual fallback",
			EnableWebSearch: true,
			Pinned:          true,
		},
		{
			Name:        "Ticketing System Override",
			GPTID:       "ce-owned-001",
			Description: "Overridden description",
		},
	}
	settings := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	if err := settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.applyDiscoveredAgents([]auth.AccountToken{acc}, map[string][]discoveredAgent{acc.ID: parseAgentListPayload(root)}, 0); err != nil {
		t.Fatal(err)
	}
	srv := &Server{settings: settings, tokens: store}

	list := srv.listResolvedAgents(false)
	slugs := make([]string, len(list))
	for i, a := range list {
		slugs[i] = a.Slug
	}
	wantSlugs := []string{"ticketing-system", "fallback-bot", "analyst", "meeting-agenda-minutes"}
	if !slices.Equal(slugs, wantSlugs) {
		t.Fatalf("listResolvedAgents(false) = %v, want %v", slugs, wantSlugs)
	}

	// Verify resolveAgent accepts slug, agent/<slug>, gptId, ask_<slug>, displayName.
	for _, id := range []string{"ticketing-system", "agent/ticketing-system", "ce-owned-001", "ask_ticketing_system", "Ticketing System Override"} {
		a, ok := srv.resolveAgent(id)
		if !ok || a.GPTID != "ce-owned-001" {
			t.Fatalf("resolveAgent(%q) = (%+v, %v)", id, a, ok)
		}
		if a.Description != "Overridden description" || !a.Manual {
			t.Fatalf("manual override did not apply: %+v", a)
		}
	}
	if _, ok := srv.resolveAgent("plugin-ext-009"); ok {
		t.Fatal("CopilotPlugin must not resolve as callable agent")
	}
	if _, ok := srv.resolveAgent("ce-shared-002"); ok {
		t.Fatal("denylisted agent must not resolve")
	}

	// PinnedAgents explicitly selects promoted MCP agents.
	cfg.PinnedAgents = []string{"analyst", "fallback-bot"}
	if err := settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	promoted := srv.promotedMCPAgents()
	if len(promoted) != 2 || promoted[0].Slug != "analyst" || promoted[1].Slug != "fallback-bot" {
		t.Fatalf("promotedMCPAgents(pinned) = %+v", promoted)
	}

	// Without PinnedAgents, effectiveAgentMCPDedicatedLimit caps the list.
	cfg.PinnedAgents = nil
	cfg.AgentMCPDedicatedLimit = 2
	if err := settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	promoted = srv.promotedMCPAgents()
	if len(promoted) != 2 || promoted[0].Slug != "ticketing-system" || promoted[1].Slug != "fallback-bot" {
		t.Fatalf("promotedMCPAgents(limit=2) = %+v", promoted)
	}

	// DisableDedicatedAgentTools forces 0 promoted MCP tools.
	cfg.DisableDedicatedAgentTools = true
	if err := settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	if got := srv.promotedMCPAgents(); len(got) != 0 {
		t.Fatalf("expected 0 promoted agents when disabled, got %+v", got)
	}

	// DisableAgentDiscovery keeps manual agents only.
	cfg.DisableAgentDiscovery = true
	if err := settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	list = srv.listResolvedAgents(true)
	if len(list) != 2 || list[0].Slug != "fallback-bot" || list[1].GPTID != "ce-owned-001" {
		t.Fatalf("expected only manual agents when discovery disabled, got %+v", list)
	}
}

func TestAgentSettingsBackwardCompatAndValidation(t *testing.T) {
	var legacy runtimeSettings
	if err := json.Unmarshal([]byte(`{"maxToolCallsPerTurn":8,"contextWindow":128000}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if !legacy.agentDiscoveryEnabled() {
		t.Fatal("legacy settings.json must default agent discovery to enabled")
	}
	if got := legacy.effectiveAgentMCPDedicatedLimit(); got != 12 {
		t.Fatalf("legacy effectiveAgentMCPDedicatedLimit() = %d, want 12", got)
	}

	v := defaultRuntimeSettings()
	v.AgentMCPDedicatedLimit = -1
	if err := validateSettings(v); err == nil {
		t.Fatal("expected error for negative agentMcpDedicatedLimit")
	}
	v.AgentMCPDedicatedLimit = 51
	if err := validateSettings(v); err == nil {
		t.Fatal("expected error for agentMcpDedicatedLimit > 50")
	}
	v.AgentMCPDedicatedLimit = 12
	v.ManualAgents = []manualAgentConfig{{Name: "No ID"}}
	if err := validateSettings(v); err == nil {
		t.Fatal("expected error for missing gptId")
	}
	v.ManualAgents = []manualAgentConfig{{GPTID: "id-1"}}
	if err := validateSettings(v); err == nil {
		t.Fatal("expected error for missing name")
	}
	v.ManualAgents = []manualAgentConfig{{GPTID: "id-1", Name: "Bad Slug", Slug: "!!!"}}
	if err := validateSettings(v); err == nil {
		t.Fatal("expected error for invalid slug")
	}
	v.ManualAgents = []manualAgentConfig{
		{GPTID: "id-1", Name: "Dup 1"},
		{GPTID: "ID-1", Name: "Dup 2"},
	}
	if err := validateSettings(v); err == nil {
		t.Fatal("expected error for duplicate gptId")
	}
	v.ManualAgents = []manualAgentConfig{{GPTID: "id-1", Name: "Valid Agent", Slug: "My Custom Bot!"}}
	s := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	if err := s.save(v); err != nil {
		t.Fatal(err)
	}
	saved := s.get().ManualAgents[0]
	if saved.Slug != "my-custom-bot" || saved.Source != "MOS3" || saved.Type != "CustomEngineCopilot" {
		t.Fatalf("manual agent normalization failed: %+v", saved)
	}
}

func TestSyncModelSelectorsPopulatesAgentsInSingleCall(t *testing.T) {
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{
		AccessToken:  "synthetic-chat",
		RefreshToken: "synthetic-refresh",
		ExpiresAt:    time.Now().Add(time.Hour),
		HomeOID:      "single-call-oid",
		TenantID:     "synthetic-tenant",
	})
	if err != nil {
		t.Fatal(err)
	}

	var navCalls atomic.Int32
	origTransport := http.DefaultTransport
	http.DefaultTransport = selectorTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "login.microsoftonline.com" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"synthetic-web","expires_in":3600}`)),
			}, nil
		}
		if r.URL.String() == modelSelectorURL {
			navCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(testRefreshNavPanePayload)),
			}, nil
		}
		return nil, http.ErrAbortHandler
	})
	defer func() { http.DefaultTransport = origTransport }()

	settings := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	srv := &Server{settings: settings, tokens: store}
	result, err := srv.syncModelSelectors(context.Background())
	if err != nil {
		t.Fatalf("syncModelSelectors failed: %v", err)
	}
	if result.SyncedAccounts != 1 || result.PublishedModels != 1 {
		t.Fatalf("unexpected model sync result: %+v", result)
	}
	if got := navCalls.Load(); got != 1 {
		t.Fatalf("RefreshNavPane called %d times, want 1", got)
	}
	if _, err := os.Stat(settings.path + ".tones"); err != nil {
		t.Fatalf("missing .tones snapshot: %v", err)
	}
	if _, err := os.Stat(settings.path + ".agents"); err != nil {
		t.Fatalf("missing .agents snapshot: %v", err)
	}
	agents := srv.listResolvedAgents(true)
	if len(agents) != 6 {
		t.Fatalf("expected 6 agents (5 callable + 1 plugin) from single RefreshNavPane call, got %d", len(agents))
	}
	if snap := settings.agentRegistrySnapshot(); len(snap.Accounts[acc.ID]) != 6 {
		t.Fatalf("expected 6 persisted agents for account %s, got %d", acc.ID, len(snap.Accounts[acc.ID]))
	}
}
