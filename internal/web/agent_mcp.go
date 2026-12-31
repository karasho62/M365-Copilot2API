package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

const (
	agentIDHeaderName            = "X-M365-Agent-Id"
	ephemeralHeaderName          = "X-M365-Ephemeral"
	mcpSessionHeader             = "Mcp-Session-Id"
	mcpProtocolLatest            = "2025-03-26"
	mcpProtocolLegacy            = "2024-11-05"
	agentMCPServerName           = "m365-copilot2api-agents"
	agentMCPServerVer            = "1.0.0"
	maxAgentMCPSessionsGlobal    = 64
	maxAgentMCPSessionsPerTenant = 16
)

// agentCloudClientFactory creates an account-scoped M365CloudClient for
// immediate ephemeral conversation deletion. Tests may swap this hook.
var agentCloudClientFactory = func(clientID, tenantID, refreshToken string, changed func(oldToken, newToken string) error) *M365CloudClient {
	client := NewM365CloudClientWithRefresh(clientID, tenantID, refreshToken, changed)
	client.httpClient = &http.Client{Timeout: 10 * time.Second}
	return client
}

type agentMCPSession struct {
	id     string
	tenant string
	ch     chan string
}

type agentSummary struct {
	GPTID            string `json:"gpt_id"`
	Slug             string `json:"slug"`
	DisplayName      string `json:"display_name"`
	ModelID          string `json:"model_id"`
	MCPToolName      string `json:"mcp_tool"`
	Type             string `json:"type,omitempty"`
	Source           string `json:"source,omitempty"`
	IsOwner          bool   `json:"is_owner,omitempty"`
	AcquisitionState string `json:"acquisition_state,omitempty"`
	SchemaName       string `json:"schema_name,omitempty"`
}

func summarizeAgent(a resolvedAgent) agentSummary {
	return agentSummary{
		GPTID:            a.GPTID,
		Slug:             a.Slug,
		DisplayName:      a.DisplayName,
		ModelID:          a.ModelID,
		MCPToolName:      a.MCPToolName,
		Type:             a.Type,
		Source:           a.Source,
		IsOwner:          a.IsOwner,
		AcquisitionState: a.AcquisitionState,
		SchemaName:       a.SchemaName,
	}
}

type agentInvokeResult struct {
	Status             string                       `json:"status"`
	Agent              agentSummary                 `json:"agent"`
	SessionID          string                       `json:"session_id,omitempty"`
	ConversationID     string                       `json:"conversation_id,omitempty"`
	Reply              string                       `json:"reply"`
	InteractiveCards   []chathub.InteractiveCard    `json:"interactive_cards,omitempty"`
	References         map[string]chathub.Reference `json:"references,omitempty"`
	SuggestedResponses []chathub.SuggestedResponse  `json:"suggested_responses,omitempty"`
	EphemeralDeleted   bool                         `json:"ephemeral_deleted,omitempty"`
	Warning            string                       `json:"warning,omitempty"`
}

func (a resolvedAgent) toChathubTarget() *chathub.AgentTarget {
	return &chathub.AgentTarget{
		ID:              a.GPTID,
		Source:          firstNonEmpty(a.Source, "MOS3"),
		Version:         a.Version,
		Type:            a.Type,
		CompliantName:   a.CompliantAgentName,
		GPTIdentifier:   cloneMapAny(a.GPTIdentifier),
		EnableWebSearch: a.EnableWebSearch,
	}
}

func agentAccountScopeFor(agent resolvedAgent) modelAccountScope {
	if agent.Manual || len(agent.AccountIDs) == 0 {
		return nil
	}
	scope := make(modelAccountScope, len(agent.AccountIDs))
	for _, id := range agent.AccountIDs {
		if id = strings.TrimSpace(id); id != "" {
			scope[id] = true
		}
	}
	if len(scope) == 0 {
		return nil
	}
	return scope
}

func defaultAgentTone(agent resolvedAgent, toneOverride string) string {
	if t := strings.TrimSpace(toneOverride); t != "" {
		return t
	}
	if agent.CompliantAgentName == "ResearcherAgent" || strings.HasSuffix(strings.ToLower(agent.GPTID), ".dr_work") {
		return ""
	}
	return "Magic"
}

func agentNeedsUpgradeWarning(agent resolvedAgent) string {
	if strings.EqualFold(strings.TrimSpace(agent.AcquisitionState), "NeedsConsentForUpgrade") {
		return fmt.Sprintf("agent %q has acquisitionState=NeedsConsentForUpgrade; if upstream rejects this request, open the agent in Microsoft 365 Web and grant upgrade consent.", agent.DisplayName)
	}
	return ""
}

func interactiveCardStatus(cards []chathub.InteractiveCard) string {
	if len(cards) == 0 {
		return "completed"
	}
	hasConfirmation := false
	hasInput := false
	for _, c := range cards {
		switch strings.ToLower(strings.TrimSpace(c.Kind)) {
		case "auth":
			return "auth_required"
		case "confirmation":
			hasConfirmation = true
		case "user_input":
			hasInput = true
		}
	}
	if hasConfirmation {
		return "confirmation_required"
	}
	if hasInput {
		return "input_required"
	}
	return "completed"
}

func formatInteractiveCardsMarkdown(cards []chathub.InteractiveCard) string {
	if len(cards) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cards))
	for _, c := range cards {
		label := strings.TrimSpace(c.MessageType)
		if label == "" {
			switch strings.ToLower(strings.TrimSpace(c.Kind)) {
			case "auth":
				label = "AuthRequired"
			case "confirmation":
				label = "ConfirmationCard"
			case "user_input":
				label = "UserInputRequired"
			default:
				label = "AdaptiveCard"
			}
		}
		var body string
		switch {
		case c.Title != "" && c.BodyText != "" && !strings.Contains(c.BodyText, c.Title):
			body = c.Title + ": " + c.BodyText
		case c.BodyText != "":
			body = c.BodyText
		case c.Title != "":
			body = c.Title
		default:
			body = "Please review and respond directly in Microsoft 365 Web."
		}
		line := fmt.Sprintf("**[Action Required: %s]** %s", label, body)
		if c.AuthURL != "" && !strings.Contains(line, c.AuthURL) {
			line += "\nAuth URL: " + c.AuthURL
		}
		parts = append(parts, line)
	}
	return strings.Join(parts, "\n\n")
}

func mergeAgentReplyWithCards(resText string, cards []chathub.InteractiveCard) string {
	cardMD := formatInteractiveCardsMarkdown(cards)
	if cardMD == "" {
		return resText
	}
	trimmed := strings.TrimSpace(resText)
	if trimmed == "" || trimmed == strings.TrimSpace(chathub.SummarizeInteractiveCards(cards)) {
		return cardMD
	}
	if strings.Contains(resText, cardMD) {
		return resText
	}
	return strings.TrimRight(resText, "\n") + "\n\n" + cardMD
}

func (s *Server) recordAgentSessionAndUsage(r *http.Request, acc auth.AccountToken, agent resolvedAgent, endpoint string, stream, ephemeral bool, conversationID, prompt, reply string, startedAt time.Time) {
	if s == nil {
		return
	}
	if !ephemeral && conversationID != "" && s.conversationManager != nil {
		s.conversationManager.Record(conversationID, acc.ID, prompt)
		if s.conversationManager.ShouldCleanup() {
			if cleaned := s.conversationManager.Cleanup(); len(cleaned) > 0 {
				log.Printf("[conversation-manager] auto-cleaned %d conversations", len(cleaned))
			}
		}
	}
	if s.usage != nil {
		apiKey := ""
		if r != nil {
			apiKey = extractAPIKey(r)
		}
		var durMs int64
		if !startedAt.IsZero() {
			durMs = time.Since(startedAt).Milliseconds()
		}
		s.usage.record(UsageRecord{
			Time:              time.Now(),
			APIKeyPrefix:      apiKey,
			AccountEmail:      acc.Email,
			Model:             firstNonEmpty(agent.ModelID, "agent/"+agent.Slug),
			ModelVerification: "agent",
			UpstreamTone:      defaultAgentTone(agent, ""),
			UpstreamModel:     agent.GPTID,
			Endpoint:          endpoint,
			Stream:            stream,
			InputTokens:       EstimateTokens(prompt),
			OutputTokens:      EstimateTokens(reply),
			DurationMs:        durMs,
			Status:            http.StatusOK,
		})
	}
}

func (s *Server) deleteEphemeralAgentConversation(acc auth.AccountToken, conversationID string) bool {
	if conversationID == "" {
		return false
	}
	if acc.RefreshToken == "" || acc.TID == "" {
		log.Printf("[agent-mcp] ephemeral delete skipped conv=%s account=%s: missing refresh token or tenant id", conversationID, acc.ID)
		return false
	}
	if agentCloudClientFactory == nil {
		return false
	}
	clientID := resolveM365ClientID(acc)
	client := agentCloudClientFactory(clientID, acc.TID, acc.RefreshToken, func(oldToken, newToken string) error {
		if s != nil && s.tokens != nil {
			return s.tokens.UpdateRefreshToken(acc.ID, newToken, oldToken)
		}
		return nil
	})
	if client == nil {
		return false
	}
	if err := client.DeleteConversation(conversationID); err != nil {
		log.Printf("[agent-mcp] ephemeral delete failed conv=%s account=%s err=%v", conversationID, acc.ID, err)
		return false
	}
	return true
}

func (s *Server) invokeM365Agent(ctx context.Context, r *http.Request, tenant string, agent resolvedAgent, message, sessionKey string, reset, ephemeral bool, toneOverride string, streamDelta func(string) error) (agentInvokeResult, error) {
	startedAt := time.Now()
	message = strings.TrimSpace(message)
	if message == "" {
		return agentInvokeResult{}, errors.New("message is required")
	}
	warning := agentNeedsUpgradeWarning(agent)
	scope := agentAccountScopeFor(agent)
	cfg := s.runtimeConfig()

	var (
		explicitID     string
		convID         string
		sessID         string
		boundAccountID string
	)
	if !ephemeral {
		sessionKey = strings.TrimSpace(sessionKey)
		if sessionKey == "" {
			sessionKey = uuid.NewString()
		}
		explicitID = "mcp-agent:" + agent.Slug + ":" + sessionKey
		if s.sessionResolver != nil {
			if reset {
				s.sessionResolver.DeleteExplicitForAgent(tenant, agent.GPTID, explicitID)
			} else if existing, ok := s.sessionResolver.GetExplicitForAgent(tenant, agent.GPTID, explicitID); ok {
				convID = existing.ConversationID
				sessID = existing.SessionID
				boundAccountID = existing.AccountID
			}
		}
	}

	callCtx := ctx
	if callCtx == nil {
		callCtx = context.Background()
	}
	if _, hasDeadline := callCtx.Deadline(); !hasDeadline && cfg.ChatTimeoutSeconds > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, time.Duration(cfg.ChatTimeoutSeconds)*time.Second)
		defer cancel()
	}

	acc, err := s.resolveModelAccount(callCtx, boundAccountID, scope)
	if err != nil {
		return agentInvokeResult{Agent: summarizeAgent(agent), Warning: warning}, err
	}
	if acc.OID == "" || acc.TID == "" {
		if o, t := extractOIDTID(acc.AccessToken); o != "" {
			acc.OID, acc.TID = o, t
		}
	}
	if acc.OID == "" || acc.TID == "" {
		return agentInvokeResult{Agent: summarizeAgent(agent), Warning: warning}, errors.New("account missing oid/tid")
	}

	var loc chathubLocale
	if r != nil {
		loc = parseLocaleFromHeaders(r)
	} else {
		loc = chathubLocale{Locale: "en-us", Market: "en-us", TimeZone: "UTC", DeviceOS: "Windows"}
	}

	req := chathub.Request{
		Text:              message,
		Tone:              defaultAgentTone(agent, toneOverride),
		ConversationID:    convID,
		SessionID:         sessID,
		Agent:             agent.toChathubTarget(),
		LicenseType:       cfg.LicenseType,
		Scenario:          cfg.Scenario,
		DisableMemory:     false,
		Locale:            loc.Locale,
		Market:            loc.Market,
		TimeZone:          loc.TimeZone,
		TimeZoneOffset:    loc.TimeZoneOffset,
		DeviceOS:          loc.DeviceOS,
		FirstTokenTimeout: time.Duration(cfg.FirstTokenTimeoutSeconds) * time.Second,
	}

	account := chathub.Account{AccessToken: acc.AccessToken, OID: acc.OID, TID: acc.TID}
	var res chathub.Result
	if streamDelta != nil {
		res, err = s.chatWithAccountEvents(callCtx, acc.ID, account, req, func(ev chathub.StreamEvent) error {
			if ev.Kind == "text" && ev.Text != "" {
				return streamDelta(ev.Text)
			}
			return nil
		})
	} else {
		res, err = s.chatWithAccount(callCtx, acc.ID, account, req)
	}
	if err != nil {
		if warning != "" {
			err = fmt.Errorf("%w (%s)", err, warning)
		}
		return agentInvokeResult{Agent: summarizeAgent(agent), SessionID: sessionKey, Warning: warning}, err
	}

	status := interactiveCardStatus(res.InteractiveCards)
	ephemeralDeleted := false
	if ephemeral && res.ConversationID != "" {
		ephemeralDeleted = s.deleteEphemeralAgentConversation(acc, res.ConversationID)
	} else if !ephemeral && s.sessionResolver != nil && res.ConversationID != "" {
		historyBody := oaiReq{
			Model:    agent.ModelID,
			Messages: []oaiMsg{{Role: "user", Content: message}},
			agentID:  agent.GPTID,
		}
		s.sessionResolver.BindForAgent(tenant, explicitID, res.SessionID, res.ConversationID, acc.ID, &historyBody, res.Text, r)
	}
	s.recordAgentSessionAndUsage(r, acc, agent, "/v1/agents/mcp", streamDelta != nil, ephemeral, res.ConversationID, message, res.Text, startedAt)

	out := agentInvokeResult{
		Status:             status,
		Agent:              summarizeAgent(agent),
		ConversationID:     res.ConversationID,
		Reply:              res.Text,
		InteractiveCards:   res.InteractiveCards,
		References:         res.References,
		SuggestedResponses: res.SuggestedResponses,
		EphemeralDeleted:   ephemeralDeleted,
		Warning:            warning,
	}
	if !ephemeral {
		out.SessionID = sessionKey
	}
	return out, nil
}

func agentMCPToolDescription(a resolvedAgent) string {
	ownerLabel := "shared"
	if a.IsOwner {
		ownerLabel = "owner"
	}
	parts := []string{
		fmt.Sprintf("Ask M365 agent %q (type=%s, %s, slug=%s", a.DisplayName, a.Type, ownerLabel, a.Slug),
	}
	if a.SchemaName != "" {
		parts = append(parts, "schema="+a.SchemaName)
	}
	desc := strings.Join(parts, ", ") + ")."
	if strings.TrimSpace(a.Description) != "" {
		desc += " " + strings.TrimSpace(a.Description)
	}
	if warn := agentNeedsUpgradeWarning(a); warn != "" {
		desc += " WARNING: " + warn
	}
	return desc
}

func (s *Server) buildAgentMCPTools() []map[string]any {
	tools := []map[string]any{
		{
			"name":        "m365_list_agents",
			"description": "List discovered and manually configured Microsoft 365 Copilot agents available through this gateway.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Optional case-insensitive filter matching display name, slug, gptId, schemaName, or description.",
					},
					"include_plugins": map[string]any{
						"type":        "boolean",
						"description": "Include non-callable CopilotPlugin entries when true.",
					},
				},
			},
		},
		{
			"name":        "m365_ask_agent",
			"description": "Send a message to any callable Microsoft 365 Copilot agent by slug, model id (agent/<slug>), MCP tool name, display name, or gptId. Preserves multi-turn sessions via session_id and never auto-confirms interactive cards.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent": map[string]any{
						"type":        "string",
						"description": "Target agent slug, agent/<slug>, MCP tool name, display name, or gptId.",
					},
					"message": map[string]any{
						"type":        "string",
						"description": "User prompt to send to the agent.",
					},
					"session_id": map[string]any{
						"type":        "string",
						"description": "Optional session identifier to continue a multi-turn conversation with this agent.",
					},
					"reset": map[string]any{
						"type":        "boolean",
						"description": "Start a fresh conversation by clearing any existing binding for session_id.",
					},
					"ephemeral": map[string]any{
						"type":        "boolean",
						"description": "Run a one-shot turn and immediately delete the cloud conversation afterward.",
					},
					"tone": map[string]any{
						"type":        "string",
						"description": "Optional upstream tone override.",
					},
				},
				"required": []string{"agent", "message"},
			},
		},
		{
			"name":        "m365_sync_agents",
			"description": "Re-scan RefreshNavPane across enabled Microsoft 365 accounts to refresh the discovered agent registry.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}

	seen := map[string]bool{
		"m365_list_agents": true,
		"m365_ask_agent":   true,
		"m365_sync_agents": true,
	}
	for _, a := range s.promotedMCPAgents() {
		name := strings.TrimSpace(a.MCPToolName)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		tools = append(tools, map[string]any{
			"name":        name,
			"description": agentMCPToolDescription(a),
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message": map[string]any{
						"type":        "string",
						"description": "User prompt to send to this agent.",
					},
					"session_id": map[string]any{
						"type":        "string",
						"description": "Optional session identifier to continue a multi-turn conversation.",
					},
					"reset": map[string]any{
						"type":        "boolean",
						"description": "Start a fresh conversation by clearing any existing binding for session_id.",
					},
					"ephemeral": map[string]any{
						"type":        "boolean",
						"description": "Run a one-shot turn and immediately delete the cloud conversation afterward.",
					},
				},
				"required": []string{"message"},
			},
		})
	}
	return tools
}

type agentMCPJSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func mcpToolResultPayload(v any, isError bool) map[string]any {
	b, _ := json.MarshalIndent(v, "", "  ")
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(b)},
		},
		"isError": isError,
	}
}

func mcpRPCResult(id json.RawMessage, result any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"result":  result,
	}
}

func mcpRPCError(id json.RawMessage, code int, message string) map[string]any {
	var outID any = nil
	if len(id) > 0 {
		outID = json.RawMessage(id)
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      outID,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
}

func negotiateMCPProtocolVersion(requested string) string {
	switch strings.TrimSpace(requested) {
	case mcpProtocolLegacy:
		return mcpProtocolLegacy
	case mcpProtocolLatest:
		return mcpProtocolLatest
	default:
		return mcpProtocolLatest
	}
}

// handleAgentMCPJSONRPC executes one JSON-RPC 2.0 request. It returns
// (response, isNotification). When isNotification is true, callers should emit
// HTTP 202 with an empty body.
func (s *Server) handleAgentMCPJSONRPC(r *http.Request, tenant string, req agentMCPJSONRPCRequest) (map[string]any, bool) {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	switch req.Method {
	case "notifications/initialized":
		return nil, true
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		return mcpRPCResult(req.ID, map[string]any{
			"protocolVersion": negotiateMCPProtocolVersion(params.ProtocolVersion),
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": true},
			},
			"serverInfo": map[string]any{
				"name":    agentMCPServerName,
				"version": agentMCPServerVer,
			},
		}), false
	case "ping":
		return mcpRPCResult(req.ID, map[string]any{}), false
	case "tools/list":
		return mcpRPCResult(req.ID, map[string]any{
			"tools": s.buildAgentMCPTools(),
		}), false
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return mcpRPCError(req.ID, -32602, "invalid tools/call params"), false
		}
		result := s.callAgentMCPTool(r, tenant, strings.TrimSpace(params.Name), params.Arguments)
		return mcpRPCResult(req.ID, result), false
	default:
		if isNotification && strings.HasPrefix(req.Method, "notifications/") {
			return nil, true
		}
		return mcpRPCError(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method)), false
	}
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func argBool(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	v, _ := args[key].(bool)
	return v
}

func (s *Server) callAgentMCPTool(r *http.Request, tenant, name string, args map[string]any) map[string]any {
	switch name {
	case "m365_list_agents":
		includePlugins := argBool(args, "include_plugins")
		query := strings.ToLower(argString(args, "query"))
		agents := s.listResolvedAgents(includePlugins)
		filtered := make([]resolvedAgent, 0, len(agents))
		for _, a := range agents {
			if query != "" {
				hay := strings.ToLower(a.DisplayName + " " + a.Name + " " + a.Slug + " " + a.GPTID + " " + a.SchemaName + " " + a.Description + " " + a.MCPToolName)
				if !strings.Contains(hay, query) {
					continue
				}
			}
			filtered = append(filtered, a)
		}
		return mcpToolResultPayload(map[string]any{
			"count":  len(filtered),
			"agents": filtered,
		}, false)

	case "m365_sync_agents":
		res, err := s.syncAgents(r.Context())
		if err != nil {
			return mcpToolResultPayload(map[string]any{
				"error": err.Error(),
			}, true)
		}
		agents := s.listResolvedAgents(false)
		slugs := make([]string, 0, len(agents))
		for _, a := range agents {
			slugs = append(slugs, a.Slug)
		}
		return mcpToolResultPayload(map[string]any{
			"synced_accounts":   res.SyncedAccounts,
			"failed_accounts":   res.FailedAccounts,
			"discovered_agents": res.DiscoveredAgents,
			"callable_agents":   res.CallableAgents,
			"slugs":             slugs,
		}, false)

	case "m365_ask_agent":
		target := argString(args, "agent")
		message := argString(args, "message")
		if target == "" {
			return mcpToolResultPayload(map[string]any{"error": "agent is required"}, true)
		}
		if message == "" {
			return mcpToolResultPayload(map[string]any{"error": "message is required"}, true)
		}
		agent, ok := s.resolveAgent(target)
		if !ok {
			return mcpToolResultPayload(map[string]any{"error": fmt.Sprintf("agent %q not found", target)}, true)
		}
		res, err := s.invokeM365Agent(
			r.Context(), r, tenant, agent, message,
			argString(args, "session_id"),
			argBool(args, "reset"),
			argBool(args, "ephemeral"),
			argString(args, "tone"),
			nil,
		)
		if err != nil {
			return mcpToolResultPayload(map[string]any{"error": err.Error(), "warning": res.Warning}, true)
		}
		return mcpToolResultPayload(res, false)

	default:
		for _, a := range s.promotedMCPAgents() {
			if a.MCPToolName == name {
				message := argString(args, "message")
				if message == "" {
					return mcpToolResultPayload(map[string]any{"error": "message is required"}, true)
				}
				res, err := s.invokeM365Agent(
					r.Context(), r, tenant, a, message,
					argString(args, "session_id"),
					argBool(args, "reset"),
					argBool(args, "ephemeral"),
					"",
					nil,
				)
				if err != nil {
					return mcpToolResultPayload(map[string]any{"error": err.Error(), "warning": res.Warning}, true)
				}
				return mcpToolResultPayload(res, false)
			}
		}
		return mcpToolResultPayload(map[string]any{"error": fmt.Sprintf("unknown tool: %s", name)}, true)
	}
}

func (s *Server) handleAgentMCPStreamable(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		w.Header().Set("Allow", "POST, DELETE")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "GET is not supported on Streamable HTTP endpoint; use POST /v1/agents/mcp or GET /v1/agents/mcp/sse")
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "read body")
		return
	}
	var req agentMCPJSONRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(mcpRPCError(nil, -32700, "parse error"))
		return
	}
	if req.Method == "initialize" {
		sid := strings.TrimSpace(r.Header.Get(mcpSessionHeader))
		if !isValidMCPSessionID(sid) {
			sid = uuid.NewString()
		}
		w.Header().Set(mcpSessionHeader, sid)
	} else if sid := strings.TrimSpace(r.Header.Get(mcpSessionHeader)); isValidMCPSessionID(sid) {
		w.Header().Set(mcpSessionHeader, sid)
	}
	resp, isNotification := s.handleAgentMCPJSONRPC(r, tenantFromRequest(r), req)
	if isNotification {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	jsonOut(w, resp)
}

func isValidMCPSessionID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func (s *Server) registerAgentMCPSession(tenant string) (*agentMCPSession, bool) {
	sess := &agentMCPSession{
		id:     uuid.NewString(),
		tenant: tenant,
		ch:     make(chan string, 32),
	}
	s.mu.Lock()
	if s.agentMCPSessions == nil {
		s.agentMCPSessions = make(map[string]*agentMCPSession)
	}
	if len(s.agentMCPSessions) >= maxAgentMCPSessionsGlobal {
		s.mu.Unlock()
		return nil, false
	}
	tenantCount := 0
	for _, existing := range s.agentMCPSessions {
		if existing.tenant == tenant {
			tenantCount++
		}
	}
	if tenantCount >= maxAgentMCPSessionsPerTenant {
		s.mu.Unlock()
		return nil, false
	}
	s.agentMCPSessions[sess.id] = sess
	s.mu.Unlock()
	return sess, true
}

func (s *Server) removeAgentMCPSession(id string) {
	s.mu.Lock()
	delete(s.agentMCPSessions, id)
	s.mu.Unlock()
}

func (s *Server) lookupAgentMCPSession(id string) (*agentMCPSession, bool) {
	s.mu.Lock()
	sess, ok := s.agentMCPSessions[id]
	s.mu.Unlock()
	return sess, ok
}

func (s *Server) handleAgentMCPSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
		return
	}
	tenant := tenantFromRequest(r)
	sess, ok := s.registerAgentMCPSession(tenant)
	if !ok {
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "too many open MCP SSE sessions")
		return
	}
	defer s.removeAgentMCPSession(sess.id)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, _ = fmt.Fprintf(w, "event: endpoint\ndata: /v1/agents/mcp/message?sessionId=%s\n\n", sess.id)
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-sess.ch:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleAgentMCPMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "sessionId query parameter is required")
		return
	}
	sess, ok := s.lookupAgentMCPSession(sessionID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "session_not_found", "MCP SSE session not found")
		return
	}
	tenant := tenantFromRequest(r)
	if subtle.ConstantTimeCompare([]byte(sess.tenant), []byte(tenant)) != 1 {
		writeOpenAIError(w, http.StatusForbidden, "forbidden", "MCP SSE session belongs to a different tenant")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "read body")
		return
	}
	var req agentMCPJSONRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "parse error")
		return
	}
	resp, isNotification := s.handleAgentMCPJSONRPC(r, tenant, req)
	if isNotification {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	encoded, _ := json.Marshal(resp)
	select {
	case sess.ch <- string(encoded):
	case <-time.After(5 * time.Second):
		writeOpenAIError(w, http.StatusGatewayTimeout, "server_error", "MCP SSE session buffer full")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleAgentsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	includePlugins, _ := parseBoolHeader(r.URL.Query().Get("include_plugins"))
	agents := s.listResolvedAgents(includePlugins)
	jsonOut(w, map[string]any{
		"object": "list",
		"data":   agents,
		"count":  len(agents),
		"mcp_endpoints": map[string]string{
			"streamable_http": "/v1/agents/mcp",
			"sse":             "/v1/agents/mcp/sse",
		},
	})
}

func (s *Server) handleAgentsSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	res, err := s.syncAgents(r.Context())
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		jsonOut(w, map[string]any{
			"ok":     false,
			"error":  map[string]string{"type": "agent_sync_error", "message": err.Error()},
			"result": res,
		})
		return
	}
	agents := s.listResolvedAgents(false)
	jsonOut(w, map[string]any{
		"ok":     true,
		"result": res,
		"data":   agents,
		"count":  len(agents),
	})
}

func (s *Server) handleAdminAgents(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.settings == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "configuration_error", "settings store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		cfg := s.settings.get()
		snap := s.settings.agentRegistrySnapshot()
		callable := s.listResolvedAgents(false)
		all := s.listResolvedAgents(true)
		jsonOut(w, map[string]any{
			"object":              "list",
			"data":                all,
			"callable_count":      len(callable),
			"count":               len(all),
			"registry_updated_at": snap.UpdatedAt,
			"config": map[string]any{
				"disableAgentDiscovery":      cfg.DisableAgentDiscovery,
				"disableDedicatedAgentTools": cfg.DisableDedicatedAgentTools,
				"agentMcpDedicatedLimit":     cfg.AgentMCPDedicatedLimit,
				"pinnedAgents":               cfg.PinnedAgents,
				"agentAllowlist":             cfg.AgentAllowlist,
				"agentDenylist":              cfg.AgentDenylist,
				"manualAgents":               cfg.ManualAgents,
			},
			"mcp_endpoints": map[string]string{
				"streamable_http": "/v1/agents/mcp",
				"sse":             "/v1/agents/mcp/sse",
			},
		})
	case http.MethodPost:
		var req struct {
			Action                     string               `json:"action,omitempty"`
			DisableAgentDiscovery      *bool                `json:"disableAgentDiscovery,omitempty"`
			DisableDedicatedAgentTools *bool                `json:"disableDedicatedAgentTools,omitempty"`
			AgentMCPDedicatedLimit     *int                 `json:"agentMcpDedicatedLimit,omitempty"`
			PinnedAgents               *[]string            `json:"pinnedAgents,omitempty"`
			AgentAllowlist             *[]string            `json:"agentAllowlist,omitempty"`
			AgentDenylist              *[]string            `json:"agentDenylist,omitempty"`
			ManualAgents               *[]manualAgentConfig `json:"manualAgents,omitempty"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
			return
		}
		if strings.EqualFold(strings.TrimSpace(req.Action), "sync") {
			res, err := s.syncAgents(r.Context())
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				jsonOut(w, map[string]any{
					"ok":     false,
					"error":  map[string]string{"type": "agent_sync_error", "message": err.Error()},
					"result": res,
				})
				return
			}
			agents := s.listResolvedAgents(true)
			jsonOut(w, map[string]any{"ok": true, "result": res, "data": agents, "count": len(agents)})
			return
		}
		cfg := s.settings.get()
		if req.DisableAgentDiscovery != nil {
			cfg.DisableAgentDiscovery = *req.DisableAgentDiscovery
		}
		if req.DisableDedicatedAgentTools != nil {
			cfg.DisableDedicatedAgentTools = *req.DisableDedicatedAgentTools
		}
		if req.AgentMCPDedicatedLimit != nil {
			cfg.AgentMCPDedicatedLimit = *req.AgentMCPDedicatedLimit
		}
		if req.PinnedAgents != nil {
			cfg.PinnedAgents = *req.PinnedAgents
		}
		if req.AgentAllowlist != nil {
			cfg.AgentAllowlist = *req.AgentAllowlist
		}
		if req.AgentDenylist != nil {
			cfg.AgentDenylist = *req.AgentDenylist
		}
		if req.ManualAgents != nil {
			cfg.ManualAgents = *req.ManualAgents
		}
		if err := s.settings.save(cfg); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		saved := s.settings.get()
		agents := s.listResolvedAgents(true)
		jsonOut(w, map[string]any{
			"ok":    true,
			"data":  agents,
			"count": len(agents),
			"config": map[string]any{
				"disableAgentDiscovery":      saved.DisableAgentDiscovery,
				"disableDedicatedAgentTools": saved.DisableDedicatedAgentTools,
				"agentMcpDedicatedLimit":     saved.AgentMCPDedicatedLimit,
				"pinnedAgents":               saved.PinnedAgents,
				"agentAllowlist":             saved.AgentAllowlist,
				"agentDenylist":              saved.AgentDenylist,
				"manualAgents":               saved.ManualAgents,
			},
		})
	default:
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	}
}

func detectAgentTargetFromRequest(r *http.Request, body *oaiReq) (target string, ephemeral bool, isAgent bool) {
	if r != nil {
		if v, ok := parseBoolHeader(r.Header.Get(ephemeralHeaderName)); ok {
			ephemeral = v
		}
	}
	if body != nil && body.Metadata != nil && body.Metadata.Ephemeral {
		ephemeral = true
	}
	if body != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(body.Model)), "agent/") {
		return strings.TrimSpace(body.Model), ephemeral, true
	}
	if r != nil {
		if hdr := strings.TrimSpace(r.Header.Get(agentIDHeaderName)); hdr != "" {
			return hdr, ephemeral, true
		}
	}
	if body != nil && body.Metadata != nil && strings.TrimSpace(body.Metadata.AgentID) != "" {
		return strings.TrimSpace(body.Metadata.AgentID), ephemeral, true
	}
	return "", ephemeral, false
}

func (s *Server) handleOpenAIAgentChat(w http.ResponseWriter, r *http.Request, body *oaiReq, agent resolvedAgent, ephemeral bool, effort, requestID string, startedAt time.Time) {
	body.agentID = agent.GPTID
	body.ephemeral = ephemeral
	body.workIQ = false
	body.ConversationID = firstNonEmpty(body.ConversationID, body.ConversationIDC)
	body.SessionID = firstNonEmpty(body.SessionID, body.SessionIDC)
	if body.Metadata != nil && body.Metadata.CopilotTempSession {
		ephemeral = true
		body.ephemeral = true
	}

	tenant := tenantFromRequest(r)
	explicitChatID := strings.TrimSpace(r.Header.Get(sessionHeaderName))
	var (
		resolvedHistoryLen int
		boundAccountID     string
	)
	if ephemeral {
		body.ConversationID = ""
		body.SessionID = ""
	} else if s.sessionResolver != nil {
		if explicitChatID != "" {
			if b, ok := s.sessionResolver.GetExplicitForAgent(tenant, agent.GPTID, explicitChatID); ok {
				body.ConversationID = firstNonEmpty(body.ConversationID, b.ConversationID)
				body.SessionID = firstNonEmpty(body.SessionID, b.SessionID)
				boundAccountID = firstNonEmpty(body.AccountID, b.AccountID)
				resolvedHistoryLen = len(b.ContextHistory)
			}
		} else if body.ConversationID == "" && len(body.Messages) > 0 {
			res := s.sessionResolver.ResolveWithScope(r, body, false, agent.GPTID)
			if !res.IsNew {
				body.ConversationID = res.ConversationID
				body.SessionID = res.SessionID
				boundAccountID = firstNonEmpty(body.AccountID, res.AccountID)
				resolvedHistoryLen = res.HistoryLen
			}
		}
	}

	prompt, attachments := flattenPromptMessages(body.Messages, body.Attachments)
	if !ephemeral && resolvedHistoryLen > 0 && resolvedHistoryLen < len(body.Messages) {
		incPrompt, incAtt := flattenPromptMessages(body.Messages[resolvedHistoryLen:], nil)
		if strings.TrimSpace(incPrompt) != "" {
			prompt = incPrompt
			attachments = incAtt
		}
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "messages required")
		return
	}

	cfg := s.runtimeConfig()
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(cfg.ChatTimeoutSeconds)*time.Second)
	defer cancel()

	scope := agentAccountScopeFor(agent)
	acc, err := s.resolveModelAccount(ctx, firstNonEmpty(body.AccountID, boundAccountID), scope)
	if err != nil {
		writeModelRouteError(w, err)
		return
	}
	if acc.OID == "" || acc.TID == "" {
		if o, t := extractOIDTID(acc.AccessToken); o != "" {
			acc.OID, acc.TID = o, t
		}
	}
	if acc.OID == "" || acc.TID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "account_error", "account missing oid/tid")
		return
	}

	loc := parseLocaleFromHeaders(r)
	warning := agentNeedsUpgradeWarning(agent)
	req := chathub.Request{
		Text:              prompt,
		Tone:              defaultAgentTone(agent, ""),
		ConversationID:    body.ConversationID,
		SessionID:         body.SessionID,
		Attachments:       attachments,
		Agent:             agent.toChathubTarget(),
		LicenseType:       cfg.LicenseType,
		Scenario:          cfg.Scenario,
		DisableMemory:     false,
		Locale:            loc.Locale,
		Market:            loc.Market,
		TimeZone:          loc.TimeZone,
		TimeZoneOffset:    loc.TimeZoneOffset,
		DeviceOS:          loc.DeviceOS,
		FirstTokenTimeout: time.Duration(cfg.FirstTokenTimeoutSeconds) * time.Second,
	}
	account := chathub.Account{AccessToken: acc.AccessToken, OID: acc.OID, TID: acc.TID}
	modelID := firstNonEmpty(body.Model, agent.ModelID)
	completionID := "chatcmpl-" + uuid.NewString()
	_ = effort
	_ = requestID

	if body.Stream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
			return
		}
		sw := newSSEWriter(w, flusher)
		first := true
		chunk := streamChunk{ID: completionID, Object: "chat.completion.chunk", Model: modelID, Choices: make([]streamChoice, 1)}
		writeDelta := func(part string) error {
			if part == "" {
				return nil
			}
			chunk.Created = time.Now().Unix()
			chunk.Choices[0].Delta.Content = &part
			if first {
				chunk.Choices[0].Delta.Role = "assistant"
				first = false
			} else {
				chunk.Choices[0].Delta.Role = ""
			}
			return sw.dataJSON(&chunk)
		}
		var streamed strings.Builder
		res, err := s.chatWithAccountEvents(ctx, acc.ID, account, req, func(ev chathub.StreamEvent) error {
			if ev.Kind == "text" && ev.Text != "" {
				streamed.WriteString(ev.Text)
				return writeDelta(ev.Text)
			}
			return nil
		})
		if err != nil {
			if !sw.isCommitted() {
				msg := upstreamError(err)
				if warning != "" {
					msg += " (" + warning + ")"
				}
				writeOpenAIError(w, upstreamStatus(err), streamErrorCode(err), msg)
				return
			}
			_ = sw.data(mustJSON(map[string]any{"error": map[string]any{"message": upstreamError(err), "code": streamErrorCode(err)}}))
			_ = sw.data("[DONE]")
			return
		}
		finalReply := mergeAgentReplyWithCards(res.Text, res.InteractiveCards)
		extraText := ""
		if streamed.Len() == 0 {
			extraText = finalReply
		} else if cardMD := formatInteractiveCardsMarkdown(res.InteractiveCards); cardMD != "" && !strings.Contains(streamed.String(), cardMD) {
			if !strings.HasSuffix(streamed.String(), "\n") {
				extraText = "\n\n" + cardMD
			} else {
				extraText = cardMD
			}
		}
		for len(extraText) > 0 {
			part := extraText
			if len(part) > 4096 {
				end := 4096
				for end < len(part) && !utf8.RuneStart(part[end]) {
					end++
				}
				part = part[:end]
			}
			extraText = extraText[len(part):]
			_ = writeDelta(part)
		}
		ephemeralDeleted := false
		if ephemeral && res.ConversationID != "" {
			ephemeralDeleted = s.deleteEphemeralAgentConversation(acc, res.ConversationID)
			// Note: HTTP headers cannot be modified after SSE bytes are flushed,
			// so streaming clients read m365.ephemeral_deleted from the final chunk.
			// Non-streaming responses set both X-M365-Ephemeral-Deleted and the JSON field.
		} else if !ephemeral && s.sessionResolver != nil && res.ConversationID != "" {
			historyBody := *body
			historyBody.Messages = append(cloneMessages(body.Messages), oaiMsg{Role: "assistant", Content: res.Text})
			historyBody.agentID = agent.GPTID
			s.sessionResolver.BindForAgent(tenant, explicitChatID, res.SessionID, res.ConversationID, acc.ID, &historyBody, "", r)
		}
		s.recordAgentSessionAndUsage(r, acc, agent, "/v1/chat/completions", true, ephemeral, res.ConversationID, prompt, finalReply, startedAt)
		m365Meta := map[string]any{
			"kind":              "agent",
			"status":            interactiveCardStatus(res.InteractiveCards),
			"agent":             summarizeAgent(agent),
			"conversation_id":   res.ConversationID,
			"ephemeral_deleted": ephemeralDeleted,
		}
		if len(res.InteractiveCards) > 0 {
			m365Meta["interactive_cards"] = res.InteractiveCards
		}
		if warning != "" {
			m365Meta["warning"] = warning
		}
		finishChunk := map[string]any{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   modelID,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"m365":    m365Meta,
		}
		_ = sw.data(mustJSON(finishChunk))
		_ = sw.data("[DONE]")
		return
	}

	res, err := s.chatWithAccount(ctx, acc.ID, account, req)
	if err != nil {
		msg := upstreamError(err)
		if warning != "" {
			msg += " (" + warning + ")"
		}
		writeOpenAIError(w, upstreamStatus(err), streamErrorCode(err), msg)
		return
	}
	ephemeralDeleted := false
	if ephemeral && res.ConversationID != "" {
		ephemeralDeleted = s.deleteEphemeralAgentConversation(acc, res.ConversationID)
		if ephemeralDeleted {
			w.Header().Set("X-M365-Ephemeral-Deleted", "1")
		} else {
			w.Header().Set("X-M365-Ephemeral-Deleted", "0")
		}
	} else if !ephemeral && s.sessionResolver != nil && res.ConversationID != "" {
		historyBody := *body
		historyBody.Messages = append(cloneMessages(body.Messages), oaiMsg{Role: "assistant", Content: res.Text})
		historyBody.agentID = agent.GPTID
		s.sessionResolver.BindForAgent(tenant, explicitChatID, res.SessionID, res.ConversationID, acc.ID, &historyBody, "", r)
	}
	reply := mergeAgentReplyWithCards(res.Text, res.InteractiveCards)
	s.recordAgentSessionAndUsage(r, acc, agent, "/v1/chat/completions", false, ephemeral, res.ConversationID, prompt, reply, startedAt)
	status := interactiveCardStatus(res.InteractiveCards)
	m365Meta := map[string]any{
		"kind":              "agent",
		"status":            status,
		"agent":             summarizeAgent(agent),
		"conversation_id":   res.ConversationID,
		"ephemeral_deleted": ephemeralDeleted,
	}
	if len(res.InteractiveCards) > 0 {
		m365Meta["interactive_cards"] = res.InteractiveCards
	}
	if len(res.References) > 0 {
		m365Meta["references"] = res.References
	}
	if len(res.SuggestedResponses) > 0 {
		m365Meta["suggested_responses"] = res.SuggestedResponses
	}
	if warning != "" {
		m365Meta["warning"] = warning
	}
	_ = startedAt
	pt := EstimateTokens(prompt)
	ct := EstimateTokens(reply)
	jsonOut(w, map[string]any{
		"id":      completionID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelID,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": reply},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct},
		"m365":  m365Meta,
	})
}
