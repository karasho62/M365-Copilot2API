package chathub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"m365-copilot2api/internal/outbound"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// ErrRateLimitNotice identifies the human-readable rate-limit response that
// ChatHub sometimes sends through the text channel instead of HTTP 429.
// Callers must independently probe the account before marking it unhealthy.
var ErrRateLimitNotice = errors.New("upstream rate-limit notice")

var ErrEmptyCompletion = errors.New("upstream returned empty completion; tone may be unavailable for this tenant")

var ErrImageLimit = errors.New("upstream image generation daily limit reached")

var ErrOffensiveContent = errors.New("upstream content policy flagged as offensive")

// ErrModelNotEntitled identifies the human-readable notice ChatHub sends when
// the account's license does not include the requested model. It arrives on the
// text channel as a normal assistant message, so callers must not treat it as a
// successful answer.
var ErrModelNotEntitled = errors.New("upstream model entitlement notice")

// ModelEntitlementError carries the exact upstream notice so the web layer can
// return it verbatim while still matching ErrModelNotEntitled with errors.Is.
type ModelEntitlementError struct {
	Notice string
}

func (e *ModelEntitlementError) Error() string { return e.Notice }

func (e *ModelEntitlementError) Is(target error) bool { return target == ErrModelNotEntitled }

var ErrFirstTokenTimeout = errors.New("upstream first text token timeout")

var contentPolicyPatterns = []string{
	"很抱歉，我无法响应",
	"我很抱歉，我无法响应",
	"很抱歉，我无法",
	"抱歉，我无法",
	"i'm sorry, i can't respond",
	"i'm sorry, i cannot respond",
	"i apologize, i cannot",
	// Copilot's canned "could not answer" fallback. Passing this through as a
	// normal assistant turn hides the real failure from the caller.
	"wasn't able to respond to that",
	"wasn't able to respond",
	"unable to respond to that",
	"something else i can help with",
	"抱歉，我无法回答这个问题",
	"抱歉，我现在无法回答",
}

func IsContentPolicyBlock(text string) bool {
	if len(text) > 300 {
		return false
	}
	low := strings.ToLower(text)
	for _, p := range contentPolicyPatterns {
		if strings.Contains(low, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

var entitlementKeywords = []string{
	"requires a premium license",
	"requires premium license",
	"not available with your current license",
	"isn't available with your current license",
	"unavailable with your current license",
	"not available under your current license",
	"isn't available under your current license",
	"unavailable under your current license",
}

var entitlementContinuations = []string{
	"to use this model",
	"to use it",
	"to use",
	"to access this model",
	"to access it",
	"for this model",
	"for this feature",
}

var entitlementRetryPhrases = []string{
	"choose another model and try again",
	"choose a different model and try again",
	"select another model and try again",
	"try again with another model",
	"try another model",
	"switch to another model",
	"switch models",
	"use another model",
	"use a different model",
}

// entitlementNotice reports whether text is a ChatHub license notice rather
// than an ordinary answer that happens to mention one. It accepts the observed
// notices and close wording variants, but only when the notice is the whole
// response: the matched clause may be followed by punctuation, a short
// "to use this model"-style continuation, and an optional retry instruction.
// A real answer that quotes the notice or explains it therefore does not match.
func entitlementNotice(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || len(trimmed) > 300 {
		return "", false
	}
	low := strings.ToLower(trimmed)
	idx, phrase := -1, ""
	for _, kw := range entitlementKeywords {
		if i := strings.Index(low, kw); i >= 0 && (idx < 0 || i < idx) {
			idx, phrase = i, kw
		}
	}
	if idx < 0 || idx > 40 {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[idx+len(phrase):])
	rest = strings.TrimLeft(rest, " \t\r\n.,;:!?-—")
	for {
		removed := false
		for _, cont := range entitlementContinuations {
			if strings.HasPrefix(strings.ToLower(rest), cont) {
				rest = strings.TrimSpace(rest[len(cont):])
				rest = strings.TrimLeft(rest, " \t\r\n.,;:!?-—")
				removed = true
				break
			}
		}
		if !removed {
			break
		}
	}
	if rest == "" {
		return trimmed, true
	}
	restLow := strings.ToLower(strings.TrimSpace(rest))
	restLow = strings.TrimRight(restLow, " \t\r\n.,;:!?")
	for _, retry := range entitlementRetryPhrases {
		if restLow == retry || (len(restLow) >= 5 && strings.HasPrefix(retry, restLow)) {
			return trimmed, true
		}
	}
	return "", false
}

func entitlementError(text string) error {
	if notice, ok := entitlementNotice(text); ok {
		return &ModelEntitlementError{Notice: notice}
	}
	return nil
}

// DialError carries the HTTP status and optional Retry-After from a failed
// WebSocket dial so the web layer can route it into the correct cooldown.
type DialError struct {
	Status     int
	RetryAfter int
	Kind       string
	cause      error
}

func (e *DialError) Error() string {
	if e.Kind != "" {
		if e.cause != nil {
			return fmt.Sprintf("ws dial: %s upstream %d: %v", e.Kind, e.Status, e.cause)
		}
		return fmt.Sprintf("ws dial: %s upstream %d", e.Kind, e.Status)
	}
	if e.cause != nil {
		return fmt.Sprintf("ws dial: upstream %d: %v", e.Status, e.cause)
	}
	return fmt.Sprintf("ws dial: upstream %d", e.Status)
}

func (e *DialError) Unwrap() error { return e.cause }

func classifyTransportError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "socks"):
		return "SOCKS5"
	case strings.Contains(msg, "no such host") || strings.Contains(msg, "no address associated") || strings.Contains(msg, "name resolution") || strings.Contains(msg, "dns"):
		return "DNS"
	case strings.Contains(msg, "tls") || strings.Contains(msg, "certificate") || strings.Contains(msg, "x509"):
		return "TLS"
	case strings.Contains(msg, "handshake"):
		return "WS_HANDSHAKE"
	case strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timeout") && strings.Contains(msg, "read"):
		// A write timeout is not a read timeout: failing to send the payload and
		// failing to receive a reply are different faults to diagnose.
		if strings.Contains(msg, "write") {
			return "WS_WRITE_TIMEOUT"
		}
		return "WS_READ_TIMEOUT"
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe") || strings.Contains(msg, "network is unreachable") || strings.Contains(msg, "connection was forcibly closed"):
		return "TCP"
	default:
		if strings.Contains(msg, "timeout") {
			if strings.Contains(msg, "write") {
				return "WS_WRITE_TIMEOUT"
			}
			return "WS_READ_TIMEOUT"
		}
		return "TCP"
	}
}

func wrapDialError(err error, status int, retryAfter int) *DialError {
	kind := ""
	if status == 0 && err != nil {
		if errors.Is(err, context.Canceled) {
			kind = "CLIENT_CANCELED"
		} else if errors.Is(err, context.DeadlineExceeded) {
			kind = "WS_READ_TIMEOUT"
		} else {
			kind = classifyTransportError(err)
		}
	}
	return &DialError{Status: status, RetryAfter: retryAfter, Kind: kind, cause: err}
}

// Phase is the 7-stage state machine for a ChatHub exchange.
// Only PayloadSent is zero-side-effect and retriable; once streaming has
// begun (any text, tool event or reused conversation) failover must not
// switch accounts.
type Phase int

const (
	PhaseInit Phase = iota
	PhaseDial
	PhaseHandshake
	PhaseUpload
	PhasePayloadSent
	PhaseStreaming
	PhaseCompleted
)

func IsRetriablePhase(p Phase) bool {
	return p == PhasePayloadSent
}

var chTrace = os.Getenv("M365_TRACE") == "1"

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

const (
	rs              = "\x1e"
	defaultTone     = "Magic"
	wsStreamHubBase = "wss://substrate.office.com/m365Copilot/StreamHub"
	// maxAttachments bounds per-request remote downloads: each image is
	// base64-encoded and held in memory alongside the multipart body.
	maxAttachments   = 10
	maxAttachmentMiB = 10

	// firstReadRetryWindow bounds how long after the payload write a first-read
	// failure may still be blamed on a pooled socket whose peer had already sent
	// FIN: the kernel write buffer accepts the payload, so the write succeeds and
	// only the first read fails. Upstream that is alive answers far sooner.
	firstReadRetryWindow = 2 * time.Second
	// Retry connections get tighter deadlines than the primary one so a dead
	// pooled socket cannot stretch a single request by tens of seconds.
	retryWriteTimeout = 5 * time.Second
	retryReadTimeout  = 15 * time.Second
)

// deadlineFor clamps a relative timeout to the request context deadline.
func deadlineFor(ctx context.Context, d time.Duration) time.Time {
	t := time.Now().Add(d)
	if dl, ok := ctx.Deadline(); ok && dl.Before(t) {
		return dl
	}
	return t
}

// classifyDialFailure keeps the upstream HTTP status classification so the web
// layer can still fail over to another account on 429/401/403/503, and retains
// unclassified HTTP status codes for callers that inspect DialError.Status.
func classifyDialFailure(resp *http.Response, err error) *DialError {
	if resp != nil {
		retryAfter := 0
		if v, _ := strconv.Atoi(resp.Header.Get("Retry-After")); v > 0 {
			retryAfter = v
		}
		log.Printf("chathub ws_dial %d Retry-After=%d", resp.StatusCode, retryAfter)
		kind := ""
		switch resp.StatusCode {
		case 429:
			kind = "QUOTA_429"
		case 503:
			kind = "OVERLOAD_503"
		case 401:
			kind = "AUTH_EXPIRED_401"
		case 403:
			kind = "FORBIDDEN_403"
		}
		return &DialError{Status: resp.StatusCode, RetryAfter: retryAfter, Kind: kind, cause: err}
	}
	if errors.Is(err, context.Canceled) {
		return &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
	}
	return wrapDialError(err, 0, 0)
}

// wsHandshake performs the SignalR handshake on conn, mapping a cancelled
// context to CLIENT_CANCELED on both the send and the receive leg.
func wsHandshake(conn *websocket.Conn, write func(int, []byte) error) error {
	if err := write(websocket.TextMessage, []byte(`{"protocol":"json","version":1}`+rs)); err != nil {
		if errors.Is(err, context.Canceled) {
			return &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
		}
		return &DialError{Status: 0, Kind: "WS_HANDSHAKE", cause: fmt.Errorf("handshake send: %w", err)}
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		if errors.Is(err, context.Canceled) {
			return &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
		}
		return &DialError{Status: 0, Kind: "WS_HANDSHAKE", cause: fmt.Errorf("handshake recv: %w", err)}
	}
	return nil
}

// wsBase is a variable so tests can point the client at a local server.
var wsBase = "wss://substrate.office.com/m365Copilot/Chathub"

// Variants mirrored from the verified browser / Python probe.
const variants = "EnableMcpServerWidgets,feature.EnableMcpServerWidgets,feature.EnableLuForChatCIQ,feature.enableChatCIQPlugin,EnableRequestPlugins,feature.EnableSensitivityLabels,EnableUnsupportedUrlDetector,feature.IsCustomEngineCopilotEnabled,feature.bizchatfluxv3,feature.enablechatpages,feature.enableCodeCanvas,feature.turnOnDARecommendation,feature.IsStreamingModeInChatRequestEnabled,IncludeSourceAttributionsConcise,SkipPublishEmptyMessage,feature.EnableDeduplicatingSourceAttributions,Enable3PActionProgressMessages,feature.enableClientWebRtc,feature.EnableMeetingRecapOfSeriesMeetingWithCiq,feature.EnableReferencesListCompleteSignal,feature.StorageMessageSplitDisabled,feature.cwcallowedos,feature.disabledisallowedmsgs,feature.enableCitationsForSynthesisData,feature.enableGenerateGraphicArtOptionsSet,cdximagen,feature.EnableUpdatedUXForConfirmationDialog,feature.EnableClientFileURLSupportForOfficeWebPaidCopilot,feature.EnableDesignEditorImageGrounding,feature.EnableDesignerEditor,feature.OfficeWebToHelix,feature.OfficeDesktopToHelix,feature.M365TeamsHubToHelix,feature.OwaHubToHelix,feature.MonarchHubToHelix,feature.Win32OutlookHubToHelix,feature.MacOutlookHubToHelix,Agt_bizchat_enableGpt5ForHelix,feature.EnableImageGenInsufficientTokensThrottled,feature.EnableImageGenSystemCapacityThrottled,feature.EnableConversationShareApis,feature.IsCitationsReferencesOutputEnabled,feature.enableDeltaStreamingForReferences,feature.enableIncludeReferencesInDeltaResponse,feature.enablereferencesforagents,feature.EnableMergingPureDeltas,feature.EnableRemoveStreamingMode,feature.EnableCodeInterpreterConversion,agt_module_attr_enableReferencesForCodeInterpreter,agt_module_enableCodeInterpreterHallucinatedUrlFilter,SingletonEnvOn,cdxenablefccinmainline,EnableComposeWidget,feature.EnableContentApiandDocTypeHtmlInRichAnswers,cdxgrounding_api_v2_rich_web_answers_reference_bottom_force,cdxenablerenderforisocomp,feature.EnableSkipRehydrationForSpeCIdImages,feature.EnablePersonalization,feature.EnableBase64DataInMessageAnnotations,feature.EnableSkipEmittingMessageOnFlush,feature.EnableRemoveEmptySourceAttributions,agt_researcheragent_enableMemoryRead"

// Additional FluxV4 StreamHub (protocol 1.0) variants required for Work IQ (agent=work).
const streamHubExtraVariants = "feature.EnableTurnStateResolver,feature.IsStoringUserMessageAtTurnBeginEnabled,feature.IsReconnectReplayEnabled,feature.enableFluxV4Auto,feature.enableFluxV4DeepWork,feature.TextBasedSubscription,feature.UseChatStream,feature.enablesubscribe,feature.ForcePubSubStream,feature.EnableAuthErrorMessage,feature.EnableCIQDesktopDisplay,feature.enableescapehatchfluxv4,feature.enablestreamhubstop,feature.EnablePubSub,feature.EnableFluxV4CopilotActivityNotifications,feature.enableFluxV4,feature.EnableHelixForWork,feature.UsePayloadIdentifiers,feature.enableNameGenerationEarlyMessage,feature.EnableDeltaStreamingForNewCitation,MetricsSummaryEnabled,feature.EnableMessageExtensionAnnotations,3S.ProcessMECardTitleForEntityAnotation,feature.IsOpenApiAnnotationsEnabled,feature.EnableConnectorAnnotations,feature.turnOnWorkTabRecommendation"

// Additional ChatHub variants live-verified for M365/Copilot Studio agents (agent=Agent).
const agentExtraVariants = "feature.EnableHandoffBannerConversationFiltering,feature.IsAuthoritativeContentEnabled,feature.IsChainOfThoughtClassificationEnabled,feature.EnableChainOfThoughtClassification,feature.turnOnWorkTabRecommendation,feature.analyst_agent_parity,IncludeFederatedConnectorOS,EnableWorkIQToggle,feature.EnableConfirmationDialogEnhancedUXForFCC,feature.EnableAlwaysAllowForFCCConsequentialActions,feature.EnableInlineAuthForFCCInMainline,feature.returnNetworkInfoChatHub"

const analystExtraVariants = "feature.EnableWebFluxV3,feature.enableanalystwithasync"

const researcherExtraVariants = "feature.EnableResearcherClientPreferencesInGptContextIntializer,feature.EnableOutputFormatsCapabilityList,EnableSideloadedMosConnectors,feature.EnableReportOutputControl,feature.EnableForumInResearcherModelSelection,feature.EnableResearcherConvergedExecutionControls,feature.EnableResearcherResponseClassification,feature.EnableMinimumDeltaToPublish128,feature.EnableSourcesControlForAgents,EnableProviderIdMatchingForSyncGraphConnectors,feature.EnableTurnStateResolver,feature.IsStoringUserMessageAtTurnBeginEnabled,feature.IsReconnectReplayEnabled"

// AgentTarget identifies an M365 or Copilot Studio agent to address over ChatHub.
type AgentTarget struct {
	ID              string         `json:"id"`
	Source          string         `json:"source"`
	Version         string         `json:"version,omitempty"`
	Type            string         `json:"type,omitempty"`
	CompliantName   string         `json:"compliantName,omitempty"`
	GPTIdentifier   map[string]any `json:"gptIdentifier,omitempty"`
	EnableWebSearch bool           `json:"enableWebSearch,omitempty"`
}

// InteractiveCard represents an actionable confirmation, auth, user-input, or
// adaptive card returned by an M365/Copilot Studio agent turn.
type InteractiveCard struct {
	Kind        string         `json:"kind"` // "confirmation" | "auth" | "user_input" | "adaptive_card"
	MessageType string         `json:"messageType,omitempty"`
	Title       string         `json:"title,omitempty"`
	BodyText    string         `json:"bodyText,omitempty"`
	AuthURL     string         `json:"authUrl,omitempty"`
	Raw         map[string]any `json:"raw,omitempty"`
}

type Account struct {
	AccessToken string
	OID         string
	TID         string
}

type Request struct {
	Text                   string
	Tone                   string
	ConversationID         string
	SessionID              string
	Attachments            []Attachment
	Tools                  []Tool
	ToolChoice             any
	MCPServerURL           string
	DisableWebSearch       bool
	DisableCodeInterpreter bool
	Started                bool
	ConversationSignature  string
	PreviousMessages       []ContextMessage
	LicenseType            string
	Scenario               string
	ConnectedFederatedIDs  []string
	FeatureFlags           FeatureFlags
	DisableMemory          bool
	Locale                 string
	Market                 string
	TimeZone               string
	TimeZoneOffset         int
	DeviceOS               string
	FirstTokenTimeout      time.Duration
	Agent                  *AgentTarget
}

type FeatureFlags struct {
	MemoryV2             bool
	DeepWork             bool
	ComputerUse          bool
	RealtimeVoice        bool
	SystemPromptOverride bool
	DesignerImageGen4o   bool
	CodeCanvas           bool
	SydneyReconnect      bool
	WorkIQ               bool
}

type ContextMessage struct {
	Author      string `json:"author"`
	Description string `json:"description"`
	ContextType string `json:"contextType"`
	MessageType string `json:"messageType"`
}

// StreamEvent is the protocol-neutral event exposed while ChatHub is still
// producing a response. Text events are safe to show immediately; progress and
// tool events are normally buffered by protocol adapters.
type StreamEvent struct {
	Kind        string
	Text        string
	MessageType string
	ContentType string
	ToolName    string
	Arguments   json.RawMessage
	Raw         json.RawMessage
}

type StreamHandler func(StreamEvent) error

type Timestamps struct {
	RequestSent                  string `json:"requestSent"`
	FirstServiceResponseReceived string `json:"firstServiceResponseReceived,omitempty"`
	FirstTokenReceived           string `json:"firstTokenReceived,omitempty"`
	LastTokenReceived            string `json:"lastTokenReceived,omitempty"`
}

type Result struct {
	Text                      string
	Reasoning                 string
	ConfirmedModelID          string // Public model ID derived only from authoritative upstream response metadata.
	ConversationID            string
	SessionID                 string
	RequestID                 string
	Throttling                any
	SuggestedResponses        []SuggestedResponse
	RawResult                 string
	Events                    []json.RawMessage
	Offense                   string
	Scores                    []Score
	ConversationTransferToken string
	MeteringInformation       any
	SpokenText                string
	StorageMessageID          string
	References                map[string]Reference
	InteractiveCards          []InteractiveCard
	Timestamps                Timestamps

	// derived holds the event-derived views, which are only needed by a few
	// endpoints. It is shared by every copy of the Result.
	derived *derivedEvents
}

type derivedEvents struct {
	mu         sync.Mutex
	normalized []Event
	normDone   bool
	images     []string
	imgDone    bool
}

// NormalizedEvents returns the semantic view of Events, computed on first use.
// Callers that never read it skip a full unmarshal of every frame.
func (r *Result) NormalizedEvents() []Event {
	d := r.derived
	if d == nil {
		return NormalizeEvents(r.Events)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.normDone {
		d.normalized = NormalizeEvents(r.Events)
		d.normDone = true
	}
	return d.normalized
}

// ImageURLs returns the image URLs found in Events (or explicitly populated
// by StreamHub), computed on first use.
func (r *Result) ImageURLs() []string {
	d := r.derived
	if d == nil {
		return imageURLs(r.Events)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.imgDone {
		d.images = imageURLs(r.Events)
		d.imgDone = true
	}
	return d.images
}

// SetImages caches pre-extracted image URLs (e.g. from FluxV4 StreamHub) so
// ImageURLs returns them without re-scanning ChatHub event frames.
func (r *Result) SetImages(urls []string) {
	if r.derived == nil {
		r.derived = &derivedEvents{}
	}
	r.derived.mu.Lock()
	defer r.derived.mu.Unlock()
	if len(urls) == 0 {
		r.derived.images = nil
	} else {
		r.derived.images = append([]string(nil), urls...)
	}
	r.derived.imgDone = true
}

type SuggestedResponse struct {
	CommandText        string `json:"commandText"`
	Text               string `json:"text"`
	SuggestionCategory string `json:"suggestionCategory,omitempty"`
	ContentOrigin      string `json:"contentOrigin,omitempty"`
	HiddenText         string `json:"hiddenText,omitempty"`
	MessageID          string `json:"messageId,omitempty"`
	Author             string `json:"author,omitempty"`
	CreatedAt          string `json:"createdAt,omitempty"`
	MessageType        string `json:"messageType,omitempty"`
	Offense            string `json:"offense,omitempty"`
}

type Score struct {
	Component string  `json:"component"`
	Score     float64 `json:"score"`
}

type Reference struct {
	TargetLink          string `json:"targetLink"`
	ProviderDisplayName string `json:"providerDisplayName,omitempty"`
	Title               string `json:"title,omitempty"`
	Snippet             string `json:"snippet,omitempty"`
	LastUpdatedDate     string `json:"lastUpdatedDate,omitempty"`
	CitationRefID       string `json:"citationRefId,omitempty"`
}

type Client struct {
	HTTPHeader http.Header
	HTTPClient *http.Client
	Dialer     *websocket.Dialer
	Pool       *ConnPool
	Trace      func(map[string]any)
	// WSBase overrides the production ChatHub websocket endpoint. It is empty
	// in normal use; tests point it at a local server.
	WSBase string
}

func (c *Client) wsBase() string {
	if c != nil && c.WSBase != "" {
		return c.WSBase
	}
	return wsBase
}

func NewClient() *Client {
	h := make(http.Header)
	h.Set("Origin", "https://m365.cloud.microsoft")
	h.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	d := outbound.WebSocketDialer()
	return &Client{
		HTTPHeader: h,
		HTTPClient: outbound.HTTPClient(),
		Dialer:     d,
		Pool:       NewConnPool(d, h),
	}
}

func (c *Client) Chat(ctx context.Context, acc Account, req Request) (Result, error) {
	return c.ChatWithDelta(ctx, acc, req, nil)
}

// ChatWithEvents is the compatibility entry point for the full event stream.
// The initial implementation exposes every upstream text delta immediately;
// the existing ChatWithDelta path remains the source of truth until the
// SignalR frame parser is migrated to emit progress/tool events as well.
func (c *Client) ChatWithEvents(ctx context.Context, acc Account, req Request, handler StreamHandler) (Result, error) {
	return c.chatWithHandlers(ctx, acc, req, func(text string) error {
		if handler == nil {
			return nil
		}
		return handler(StreamEvent{Kind: "text", Text: text})
	}, handler)
}

// ChatWithDelta preserves Chat semantics while exposing upstream text deltas as
// soon as SignalR delivers them. onDelta must return quickly; returning an error
// cancels the request. Full snapshot messages are retained for final-result
// reconstruction but are not emitted as deltas, preventing duplicate text.
func (c *Client) ChatWithDelta(ctx context.Context, acc Account, req Request, onDelta func(string) error) (Result, error) {
	return c.chatWithHandlers(ctx, acc, req, onDelta, nil)
}

// ChatWithReasoning is the streaming entry point used by the OpenAI-compatible
// layer. onDelta receives answer text tokens, onReasoning receives the
// multi-step ChainOfThought transcript that ChatHub marks with
// contentOrigin=ChainOfThoughtSummary / addToChainOfThought=true.
func (c *Client) ChatWithReasoning(ctx context.Context, acc Account, req Request, onDelta func(string) error, onReasoning func(string) error) (Result, error) {
	return c.chatWithHandlers(ctx, acc, req, onDelta, func(ev StreamEvent) error {
		if ev.Kind == "reasoning" && ev.Text != "" && onReasoning != nil {
			return onReasoning(ev.Text)
		}
		return nil
	})
}

// poolEligibleFor reports whether a fresh request may consume a prewarmed
// WebSocket. Used sockets are closed, since their read loop cannot be safely reset.
func poolEligibleFor(req Request) bool {
	return req.ConversationID == "" && req.SessionID == ""
}

func (c *Client) chatWithHandlers(ctx context.Context, acc Account, req Request, onDelta func(string) error, onEvent StreamHandler) (Result, error) {
	startedAt := time.Now()
	log.Printf("chathub timing start prompt_len=%d", len(req.Text))
	if acc.AccessToken == "" || acc.OID == "" || acc.TID == "" {
		return Result{}, fmt.Errorf("missing access token / oid / tid")
	}
	if strings.TrimSpace(req.Text) == "" && len(req.Attachments) == 0 {
		return Result{}, fmt.Errorf("empty prompt and no attachments")
	}
	if req.Tone == "" {
		req.Tone = defaultTone
	}
	if req.FeatureFlags.WorkIQ && !isAgentRequest(req) {
		return c.chatStreamHub(ctx, acc, req, onDelta, onEvent)
	}
	firstTurn := req.Started
	// A prewarmed socket has URL-bound random IDs, so it is not used for
	// a continuation with explicit conversation/session IDs.
	poolEligible := poolEligibleFor(req)
	if poolEligible {
		req.SessionID = uuid.NewString()
		req.ConversationID = uuid.NewString()
		firstTurn = true
	} else {
		if req.SessionID == "" {
			req.SessionID = uuid.NewString()
			firstTurn = true
		}
		if req.ConversationID == "" {
			req.ConversationID = uuid.NewString()
			firstTurn = true
		}
	}
	requestID := uuid.NewString()
	wsURL, err := buildWSURLForRequest(c.wsBase(), acc, req, requestID)
	if err != nil {
		return Result{}, err
	}
	phase := PhaseInit
	_ = phase

	dialStarted := time.Now()
	var conn *websocket.Conn
	var pooledURL string
	var reused bool
	phase = PhaseDial

	if c.Pool != nil {
		if !poolEligible {
			// Continuation requests must dial fresh; skip pool Take entirely.
		} else {
			var poolErr error
			conn, pooledURL, reused, poolErr = c.Pool.Take(ctx, acc.OID, acc.TID, wsURL)
			if poolErr != nil {
				return Result{}, classifyDialFailure(nil, poolErr)
			}
			if reused {
				pooled, parseErr := url.Parse(pooledURL)
				if parseErr == nil {
					query := pooled.Query()
					sessionID := query.Get("X-SessionId")
					conversationID := query.Get("ConversationId")
					warmRequestID := query.Get("chatsessionid")
					if sessionID != "" && conversationID != "" && warmRequestID != "" {
						expectedReq := req
						expectedReq.SessionID = sessionID
						expectedReq.ConversationID = conversationID
						expectedURL, buildErr := buildWSURLForRequest(c.wsBase(), acc, expectedReq, warmRequestID)
						if buildErr == nil && websocketURLWithoutToken(expectedURL) == pooledURL {
							// The WebSocket URL owns these IDs; report and send the same identity.
							req.SessionID, req.ConversationID, requestID, wsURL = sessionID, conversationID, warmRequestID, pooledURL
						} else {
							parseErr = fmt.Errorf("prewarmed ChatHub URL does not match request options")
						}
					} else {
						parseErr = fmt.Errorf("prewarmed ChatHub URL is missing conversation identity")
					}
				}
				if parseErr != nil {
					_ = conn.Close()
					conn, reused = nil, false
				}
			}
			if reused {
				go func() {
					warmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					warmReqID := uuid.NewString()
					warmReq := req
					warmReq.SessionID = uuid.NewString()
					warmReq.ConversationID = uuid.NewString()
					warmURL, _ := buildWSURLForRequest(c.wsBase(), acc, warmReq, warmReqID)
					c.Pool.Warm(warmCtx, acc, warmURL)
				}()
			}
		}
	}
	attachCh := make(chan error, 1)
	if len(req.Attachments) > 0 {
		var effScenario string
		if isAgentRequest(req) {
			effScenario = "officeweb"
		} else {
			_, _, effScenario = ResolveWSProfile(req.LicenseType, req.Scenario, req.FeatureFlags.WorkIQ)
		}
		go func() {
			attachCh <- c.uploadAttachmentsWithScenario(ctx, acc, req.ConversationID, effScenario, req.Attachments)
		}()
	}
	if conn == nil {
		var resp *http.Response
		conn, resp, err = c.Dialer.DialContext(ctx, wsURL, dialHeadersForURL(c.HTTPHeader, wsURL))
		if err != nil {
			return Result{}, classifyDialFailure(resp, err)
		}
	}
	phase = PhaseHandshake

	var writeMu sync.Mutex
	wsWrite := func(msgType int, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(msgType, data)
	}

	// The connection is always closed here. Aborting the reader goroutine
	// requires a read deadline in the past, and gorilla/websocket keeps a read
	// error on a connection forever, so a connection used by a request can
	// never be handed back to the pool: a later reuse would replay the stored
	// "i/o timeout" immediately. The pool is refilled by Warm instead.
	defer func() {
		if conn != nil {
			conn.Close()
		}
	}()

	phase = PhaseUpload
	if len(req.Attachments) > 0 {
		if attachErr := <-attachCh; attachErr != nil {
			return Result{}, fmt.Errorf("upload attachment: %w", attachErr)
		}
	}

	readTimeout := 90 * time.Second
	_ = conn.SetReadDeadline(deadlineFor(ctx, 45*time.Second))
	_ = conn.SetWriteDeadline(deadlineFor(ctx, 15*time.Second))

	if !reused {
		if herr := wsHandshake(conn, wsWrite); herr != nil {
			return Result{}, herr
		}
	}

	_ = wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs))

	payload := chatPayload(req, requestID, firstTurn)
	log.Printf("chathub prompt-trace text=%d tools=%d payload=%d", len(req.Text), len(req.Tools), len(payload))
	if c.Trace != nil {
		meta := map[string]any{"stage": "chathub_payload", "attachment_count": len(req.Attachments), "payload_has_attachments": strings.Contains(payload, `"attachments"`), "attachments": []map[string]any{}}
		for _, a := range req.Attachments {
			meta["attachments"] = append(meta["attachments"].([]map[string]any), map[string]any{"type": a.Type, "mime_type": a.MimeType, "url_length": len(a.URL), "data_url": strings.HasPrefix(a.URL, "data:"), "name": a.Name})
		}
		c.Trace(meta)
	}
	log.Printf("chathub timing handshake_ms=%d", time.Since(dialStarted).Milliseconds())
	payloadSentAt := time.Now()
	ts := Timestamps{RequestSent: payloadSentAt.UTC().Format(time.RFC3339Nano)}

	// retried bounds the whole request to a single retry, shared by the payload
	// write failure and the first-read failure paths.
	retried := false
	redialed := false
	// producedData flips as soon as anything came back from upstream; from that
	// point a retry could duplicate a generated answer.
	producedData := false

	// redial replaces a pooled connection that turned out to be dead with a
	// brand new one and replays the handshake and the payload.
	redial := func(reason string) error {
		log.Printf("chathub pooled connection %s, redialing once oid=%s tid=%s", reason, acc.OID, acc.TID)
		conn.Close()
		if errors.Is(ctx.Err(), context.Canceled) {
			return &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: ctx.Err()}
		}
		retryURL, buildErr := buildWSURLForRequest(c.wsBase(), acc, req, requestID)
		if buildErr != nil {
			return buildErr
		}
		fresh, resp, freshErr := c.Pool.DialFresh(ctx, retryURL)
		if freshErr != nil {
			return classifyDialFailure(resp, freshErr)
		}
		conn = fresh
		_ = conn.SetReadDeadline(deadlineFor(ctx, retryReadTimeout))
		_ = conn.SetWriteDeadline(deadlineFor(ctx, retryWriteTimeout))
		if herr := wsHandshake(conn, wsWrite); herr != nil {
			return herr
		}
		if werr := wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs)); werr != nil {
			if errors.Is(werr, context.Canceled) {
				return &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: werr}
			}
			return &DialError{Status: 0, Kind: classifyTransportError(werr), cause: fmt.Errorf("chat send: %w", werr)}
		}
		payloadSentAt = time.Now()
		ts = Timestamps{RequestSent: payloadSentAt.UTC().Format(time.RFC3339Nano)}
		if werr := wsWrite(websocket.TextMessage, []byte(payload)); werr != nil {
			if errors.Is(werr, context.Canceled) {
				return &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: werr}
			}
			return &DialError{Status: 0, Kind: classifyTransportError(werr), cause: fmt.Errorf("chat send: %w", werr)}
		}
		readTimeout = retryReadTimeout
		return nil
	}

	if err := wsWrite(websocket.TextMessage, []byte(payload)); err != nil {
		// The only safe retry point before any data: a pooled connection that
		// turns out to be dead before the payload was delivered has sent nothing
		// upstream, so one retry on a brand new connection cannot duplicate the
		// answer.
		if !reused || c.Pool == nil {
			if errors.Is(err, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
			}
			return Result{}, &DialError{Status: 0, Kind: classifyTransportError(err), cause: fmt.Errorf("chat send: %w", err)}
		}
		retried = true
		redialed = true
		c.Pool.noteWriteRetry()
		if rerr := redial("payload write failed"); rerr != nil {
			return Result{}, rerr
		}
	}

	switch {
	case redialed:
		log.Printf("chathub timing ws_dial_ms=%d total_ms=%d reused=false (pooled-then-redialed)", time.Since(dialStarted).Milliseconds(), time.Since(startedAt).Milliseconds())
	case reused:
		log.Printf("chathub timing ws_dial_ms=0 total_ms=%d reused=true (pooled)", time.Since(startedAt).Milliseconds())
	default:
		log.Printf("chathub timing ws_dial_ms=%d total_ms=%d reused=false", time.Since(dialStarted).Milliseconds(), time.Since(startedAt).Milliseconds())
	}
	phase = PhasePayloadSent
	var firstTokenTimer *time.Timer
	var firstTokenTimeout <-chan time.Time
	if req.FirstTokenTimeout > 0 {
		firstTokenTimer = time.NewTimer(req.FirstTokenTimeout)
		firstTokenTimeout = firstTokenTimer.C
		defer firstTokenTimer.Stop()
	}

	stopFirstTokenTimer := func() {
		if firstTokenTimer != nil {
			firstTokenTimer.Stop()
			firstTokenTimeout = nil
		}
	}

	var deltas []string
	var streamed strings.Builder
	firstTextTokenReceived := false
	emitDelta := func(d string) error {
		if d == "" {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		producedData = true
		if chTrace {
			log.Printf("[trace:emitDelta] len=%d streamed=%d preview=%q", len(d), streamed.Len()+len(d), truncate(d, 80))
		}
		if !firstTextTokenReceived && strings.TrimSpace(d) != "" {
			firstTextTokenReceived = true
			stopFirstTokenTimer()
			log.Printf("chathub timing first_delta_ms=%d len=%d", time.Since(payloadSentAt).Milliseconds(), len(d))
			ts.FirstTokenReceived = time.Now().UTC().Format(time.RFC3339Nano)
			phase = PhaseStreaming
		}
		streamed.WriteString(d)
		deltas = append(deltas, d)
		if onDelta != nil {
			return onDelta(d)
		}
		return nil
	}
	// ChatHub signals text either as a full snapshot or as cursor rewrites.
	// Only the portion not already streamed may be emitted; naive prefix
	// checks misfire when upstream rewrites the whole buffer, which duplicated
	// answers (AAA…). Match any overlap and emit the tail.
	// Upstream rate limiting surfaces as a human-readable notice on the text
	// channel instead of an HTTP 429. Detect it before any real content has
	// streamed so the web layer can fail over rather than answer with it.
	// The "throttling" frame itself is per-conversation quota metadata and is
	// NOT a rate-limit signal.
	//
	// CPU note: the length guard rejects most snapshots before running the
	// five substring scans; a long answer never reaches them once streaming.
	quickGuard := func(text string) bool {
		if streamed.Len() != 0 {
			return false
		}
		return len(text) <= 4096
	}
	rateLimited := func(text string) bool {
		if !quickGuard(text) {
			return false
		}
		t := strings.ToLower(text)
		return strings.EqualFold(strings.TrimSpace(text), "Throttled") ||
			strings.Contains(t, "temporarily unable to respond to this volume of requests") ||
			strings.Contains(t, "temporarily unable to respond to this many requests") ||
			strings.Contains(t, "太多请求") ||
			strings.Contains(t, "无法响应这么多请求") ||
			strings.Contains(t, "too many requests") ||
			strings.Contains(t, "please retry") && strings.Contains(t, "later")
	}
	imageLimitDetected := func(text string) bool {
		if !quickGuard(text) {
			return false
		}
		t := strings.ToLower(text)
		return strings.Contains(t, "无法生成更多图像") || strings.Contains(t, "unable to generate more images") || strings.Contains(t, "cannot generate more images today")
	}
	contentPolicyDetected := func(text string) bool {
		if !quickGuard(text) {
			return false
		}
		return IsContentPolicyBlock(text)
	}
	// skippedSnapshots counts non-prefix rewrites dropped by emitSnapshot.
	// The messages[].text channel is the authoritative cumulative stream; the
	// writeAtCursor channel is a redundant per-token feed for the same text.
	// Concatenating both is the source of duplicated public paragraphs and
	// U+FFFD, so snapshots are reconciled once and writeAtCursor is ignored
	// outside tracing (ported from community PR #86, commit 7ddf077).
	skippedSnapshots := 0
	var snapshots snapshotReconciler
	emitSnapshot := func(snapshot string) error {
		if snapshot == "" {
			return nil
		}
		if chTrace {
			log.Printf("[trace:emitSnapshot] accepted=%d snapshot=%d", len(snapshots.last), len(snapshot))
		}
		if imageLimitDetected(snapshot) {
			return ErrImageLimit
		}
		if quickGuard(snapshot) {
			if err := entitlementError(snapshot); err != nil {
				return err
			}
		}
		if rateLimited(snapshot) {
			return ErrRateLimitNotice
		}
		if contentPolicyDetected(snapshot) {
			return ErrOffensiveContent
		}
		suffix, ok := snapshots.Apply(snapshot)
		if !ok {
			if snapshots.seen {
				skippedSnapshots++
			}
			if chTrace {
				log.Printf("[trace:emitSnapshot] skip: accepted=%d snapshot=%d (duplicate, shorter, or non-prefix)", len(snapshots.last), len(snapshot))
			}
			return nil
		}
		return emitDelta(suffix)
	}
	var final string
	var throttling any
	var rawResult string
	var events []json.RawMessage
	var suggestions []SuggestedResponse
	seenStreamTools := map[string]bool{}
	var reasoningBuf strings.Builder
	var offense string
	var scores []Score
	var conversationTransferToken string
	var meteringInformation any
	var spokenText string
	var storageMessageID string
	references := make(map[string]Reference)
	var interactiveCards []InteractiveCard
	seenCardKeys := make(map[string]bool)
	recordCard := func(m map[string]any) {
		card, ok := extractInteractiveCard(m)
		if !ok {
			return
		}
		key := interactiveCardDedupKey(card)
		if seenCardKeys[key] {
			return
		}
		seenCardKeys[key] = true
		stopFirstTokenTimer()
		interactiveCards = append(interactiveCards, card)
	}
	var firstServiceResponse bool

	type wsRead struct {
		msg []byte
		err error
	}
	var readCh chan wsRead
	var readerDone chan struct{}
	defer func() {
		if readerDone != nil {
			close(readerDone)
		}
	}()
	// startReader spawns a reader for the connection currently in conn, so a
	// redial can replace the reader along with the socket.
	startReader := func() {
		ch := make(chan wsRead, 8)
		stop := make(chan struct{})
		readCh = ch
		readerDone = stop
		go func() {
			defer close(ch)
			for {
				_ = conn.SetReadDeadline(deadlineFor(ctx, readTimeout))
				_, msg, err := conn.ReadMessage()
				select {
				case ch <- wsRead{msg: msg, err: err}:
				case <-stop:
					return
				case <-ctx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}()
	}
	startReader()
	for {
		var read wsRead
		select {
		case <-firstTokenTimeout:
			_ = conn.Close()
			return Result{}, ErrFirstTokenTimeout
		case <-ctx.Done():
			_ = conn.Close()
			if errors.Is(ctx.Err(), context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: ctx.Err()}
			}
			return Result{}, &DialError{Status: 0, Kind: "WS_READ_TIMEOUT", cause: ctx.Err()}
		case r, ok := <-readCh:
			if !ok {
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: ctx.Err()}
					}
					return Result{}, &DialError{Status: 0, Kind: "WS_READ_TIMEOUT", cause: ctx.Err()}
				}
				return Result{}, fmt.Errorf("ws read before completion: %w", io.ErrUnexpectedEOF)
			}
			read = r
		}
		if read.err != nil {
			// A pooled socket whose peer already sent FIN still accepts the
			// payload into the kernel write buffer, so the write succeeds and
			// only the first read fails. Nothing has been produced yet and the
			// failure is immediate, so one redial cannot duplicate an answer.
			if !producedData && reused && !retried && c.Pool != nil &&
				time.Since(payloadSentAt) <= firstReadRetryWindow {
				retried = true
				redialed = true
				c.Pool.noteReadRetry()
				close(readerDone)
				readerDone = nil
				if rerr := redial("first read failed immediately after the payload write"); rerr != nil {
					return Result{}, rerr
				}
				log.Printf("chathub timing ws_dial_ms=%d total_ms=%d reused=false (pooled-then-redialed)", time.Since(dialStarted).Milliseconds(), time.Since(startedAt).Milliseconds())
				startReader()
				continue
			}
			if errors.Is(read.err, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: fmt.Errorf("ws read before completion: %w", read.err)}
			}
			kind := "WS_READ_TIMEOUT"
			if strings.Contains(strings.ToLower(read.err.Error()), "timeout") || errors.Is(read.err, context.DeadlineExceeded) {
				kind = "WS_READ_TIMEOUT"
			} else {
				kind = classifyTransportError(read.err)
				if kind == "TCP" {
					kind = "WS_READ_TIMEOUT"
				}
			}
			return Result{}, &DialError{Status: 0, Kind: kind, cause: fmt.Errorf("ws read before completion: %w", read.err)}
		}
		producedData = true
		if !firstServiceResponse {
			firstServiceResponse = true
			ts.FirstServiceResponseReceived = time.Now().UTC().Format(time.RFC3339Nano)
		}
		for _, frame := range bytes.Split(read.msg, []byte(rs)) {
			b := bytes.TrimSpace(frame)
			if len(b) == 0 {
				continue
			}
			if chTrace {
				log.Printf("[trace:ws] frame_len=%d preview=%q", len(b), truncate(string(b), 120))
			}
			events = append(events, json.RawMessage(b))
			var obj map[string]any
			if err := json.Unmarshal(b, &obj); err != nil {
				continue
			}
			t, _ := obj["type"].(float64)
			target, _ := obj["target"].(string)

			// SignalR ping
			if int(t) == 6 {
				_ = wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs))
				continue
			}

			if int(t) == 1 && target == "update" {
				args, _ := obj["arguments"].([]any)
				for _, raw := range args {
					arg, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					msgs, _ := arg["messages"].([]any)
					if onEvent != nil {
						beforeTools := len(seenStreamTools)
						for _, ev := range extractToolEvents(arg, seenStreamTools) {
							if err := onEvent(ev); err != nil {
								return Result{}, err
							}
						}
						if len(seenStreamTools) > beforeTools {
							stopFirstTokenTimer()
							phase = PhaseStreaming
						}
					}

					for _, ev := range classifyUpdateMessages(msgs) {
						if ev.Kind == "reasoning" {
							if ev.Text != "" {
								stopFirstTokenTimer()
							}
							reasoningBuf.WriteString(ev.Text)
						} else if ev.Kind == "progress" || ev.Kind == "tool" {
							stopFirstTokenTimer()
						}
						if ev.Kind != "text" && onEvent != nil {
							ev.Raw = eventRaw(arg)
							if err := onEvent(ev); err != nil {
								return Result{}, err
							}
						}
					}
					toolFrame := false
					for _, mraw := range msgs {
						m, _ := mraw.(map[string]any)
						mt, _ := m["messageType"].(string)
						ct, _ := m["contentType"].(string)
						if mt == "Progress" || mt == "GeneratedCode" || mt == "GenerateGraphicArt" || ct == "SearchResults" || ct == "Code" || ct == "ToolCall" || ct == "GraphicArt" || ct == "image" || m["contentGenerationProgressList"] != nil {
							toolFrame = true
							stopFirstTokenTimer()
						}
					}
					if thr, ok := arg["throttling"]; ok {
						throttling = thr
					}
					if ctt, ok := arg["conversationTransferToken"].(string); ok && ctt != "" {
						conversationTransferToken = ctt
					}
					if mi, ok := arg["meteringInformation"]; ok && mi != nil {
						meteringInformation = mi
					}
					if srs, ok := arg["suggestedResponses"].([]any); ok {
						for _, srRaw := range srs {
							sr, ok := srRaw.(map[string]any)
							if !ok {
								continue
							}
							suggestions = append(suggestions, parseSuggestedResponse(sr))
						}
					}
					if w, ok := arg["writeAtCursor"].(string); ok && w != "" && !toolFrame && chTrace {
						log.Printf("[trace:writeAtCursor] ignored redundant delta len=%d snapshot_seen=%t", len(w), snapshots.seen)
					}
					if patches, ok := arg["patches"].([]any); ok {
						for _, praw := range patches {
							p, ok := praw.(map[string]any)
							if !ok {
								continue
							}
							op, _ := p["op"].(string)
							path, _ := p["path"].(string)
							value, _ := p["value"]
							if op != "replace" || path == "" {
								continue
							}
							parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 2)
							if len(parts) < 2 {
								continue
							}
							field := parts[1]
							switch field {
							case "spokenText":
								if vs, ok := value.(string); ok {
									spokenText = vs
								}
							}
						}
					}
					if refs, ok := arg["references"].(map[string]any); ok && len(refs) > 0 {
						for k, v := range refs {
							rm, ok := v.(map[string]any)
							if !ok {
								continue
							}
							ref := parseReference(rm)
							if ref.TargetLink != "" || ref.Title != "" {
								references[k] = ref
							}
						}
					}
					if msgs, ok := arg["messages"].([]any); ok {
						for _, mraw := range msgs {
							m, ok := mraw.(map[string]any)
							if !ok {
								continue
							}
							author, _ := m["author"].(string)
							text, _ := m["text"].(string)
							mt, _ := m["messageType"].(string)
							if o, ok := m["offense"].(string); ok && o != "" && o != "Unknown" && o != "None" {
								offense = o
							}
							if ss, ok := m["scores"].([]any); ok {
								for _, sraw := range ss {
									if sm, ok := sraw.(map[string]any); ok {
										comp, _ := sm["component"].(string)
										sc, _ := sm["score"].(float64)
										if comp != "" {
											scores = append(scores, Score{Component: comp, Score: sc})
										}
									}
								}
							}
							if st, ok := m["spokenText"].(string); ok {
								spokenText = st
							}
							if srs, ok := m["suggestedResponses"].([]any); ok && len(srs) > 0 {
								for _, srRaw := range srs {
									sr, ok := srRaw.(map[string]any)
									if !ok {
										continue
									}
									suggestions = append(suggestions, parseSuggestedResponse(sr))
								}
							}
							if mrefs, ok := m["references"].(map[string]any); ok && len(mrefs) > 0 {
								for k, v := range mrefs {
									rm, ok := v.(map[string]any)
									if !ok {
										continue
									}
									ref := parseReference(rm)
									if ref.TargetLink != "" || ref.Title != "" {
										references[k] = ref
									}
								}
							}
							if author == "bot" {
								recordCard(m)
							}
							if author == "bot" && mt == "" && text != "" {
								// ChatHub often sends the first visible text as a full snapshot,
								// followed by cursor deltas. Emit only the unseen suffix.
								if err := emitSnapshot(text); err != nil {
									return Result{}, err
								}
							}
						}
					}
				}
				continue
			}

			if int(t) == 2 {
				item, _ := obj["item"].(map[string]any)
				if item != nil {
					if smid, ok := item["storageMessageId"].(string); ok && smid != "" {
						storageMessageID = smid
					}
					if thr, ok := item["throttling"]; ok {
						throttling = thr
					}
					if ctt, ok := item["conversationTransferToken"].(string); ok && ctt != "" {
						conversationTransferToken = ctt
					}
					if sugg, ok := item["suggestedResponses"].([]any); ok && len(sugg) > 0 && len(suggestions) == 0 {
						for _, s := range sugg {
							if sm, ok := s.(map[string]any); ok {
								sr := parseSuggestedResponse(sm)
								if sr.CommandText != "" || sr.Text != "" {
									suggestions = append(suggestions, sr)
								}
							}
						}
					}
					if itemMsgs, ok := item["messages"].([]any); ok {
						for _, mraw := range itemMsgs {
							m, ok := mraw.(map[string]any)
							if !ok {
								continue
							}
							if author, _ := m["author"].(string); author == "bot" {
								recordCard(m)
							}
						}
					}
					if res, ok := item["result"].(map[string]any); ok {
						rawResult, _ = res["value"].(string)
						if imageLimitDetected(rawResult) {
							return Result{}, ErrImageLimit
						}
						if err := entitlementError(rawResult); err != nil {
							return Result{}, err
						}
						if rateLimited(rawResult) {
							return Result{}, ErrRateLimitNotice
						}
						if contentPolicyDetected(rawResult) {
							return Result{}, ErrOffensiveContent
						}
						if mi, ok := res["meteringInformation"]; ok && mi != nil {
							meteringInformation = mi
						}
						if msg, ok := res["message"].(string); ok {
							final = msg
							if imageLimitDetected(final) {
								return Result{}, ErrImageLimit
							}
							if err := entitlementError(final); err != nil {
								return Result{}, err
							}
							if rateLimited(final) {
								return Result{}, ErrRateLimitNotice
							}
							if IsContentPolicyBlock(final) {
								return Result{}, ErrOffensiveContent
							}
						}
					}
				}
				// completion frame often follows; keep reading a bit but we already have content
				continue
			}

			if int(t) == 3 {
				if errObj, ok := obj["error"].(map[string]any); ok {
					return Result{}, fmt.Errorf("chathub completion error: %v", errObj)
				}
				phase = PhaseCompleted
				ts.LastTokenReceived = time.Now().UTC().Format(time.RFC3339Nano)
				log.Printf("chathub timing completion_frame_ms=%d streamed_text=%d events=%d skipped_snapshots=%d", time.Since(payloadSentAt).Milliseconds(), streamed.Len(), len(events), skippedSnapshots)
				// Guard against streaming a rate-limit notice out as content
				// before finalizeText delivers a missing tail. The type-2
				// handler already rejects notice finals, so this only fires
				// on frame-order anomalies.
				if rateLimited(final) {
					return Result{}, ErrRateLimitNotice
				}
				if err := entitlementError(final); err != nil {
					return Result{}, err
				}
				text, ferr := finalizeText(streamed.String(), final, skippedSnapshots, emitDelta)
				if ferr != nil {
					return Result{}, ferr
				}
				if text == "" {
					text = strings.Join(deltas, "")
				}
				if imageLimitDetected(text) {
					return Result{}, ErrImageLimit
				}
				if err := entitlementError(text); err != nil {
					return Result{}, err
				}
				if rateLimited(text) {
					return Result{}, ErrRateLimitNotice
				}
				if text == "" && len(interactiveCards) > 0 {
					text = summarizeInteractiveCards(interactiveCards)
				}
				if text == "" {
					return Result{}, ErrEmptyCompletion
				}
				if offense != "" {
					return Result{}, ErrOffensiveContent
				}
				if IsContentPolicyBlock(text) {
					return Result{}, ErrOffensiveContent
				}
				result := Result{
					Text:                      text,
					Reasoning:                 reasoningBuf.String(),
					ConversationID:            req.ConversationID,
					SessionID:                 req.SessionID,
					RequestID:                 requestID,
					Throttling:                throttling,
					SuggestedResponses:        suggestions,
					Offense:                   offense,
					Scores:                    scores,
					ConversationTransferToken: conversationTransferToken,
					MeteringInformation:       meteringInformation,
					SpokenText:                spokenText,
					StorageMessageID:          storageMessageID,
					References:                references,
					InteractiveCards:          interactiveCards,
					RawResult:                 rawResult,
					Events:                    events,
					derived:                   &derivedEvents{},
					Timestamps:                ts,
				}
				if c.Pool != nil {
					go func() {
						warmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						warmReqID := uuid.NewString()
						warmReq := req
						warmReq.SessionID = uuid.NewString()
						warmReq.ConversationID = uuid.NewString()
						warmURL, _ := buildWSURLForRequest(c.wsBase(), acc, warmReq, warmReqID)
						c.Pool.Warm(warmCtx, acc, warmURL)
					}()
				}
				return result, nil
			}
		}
	}

}

// finalizeText reconciles the incrementally streamed text with the
// authoritative final message carried by the SignalR type-2 result frame.
//
// emitSnapshot drops non-prefix rewrites to stay UTF-8 safe, which can leave
// the streamed buffer incomplete — or, when an early fragment poisoned the
// prefix check, diverged from the real answer (issue #51). The final message
// is upstream's source of truth, so:
//
//   - final no longer than streamed → keep the streamed text;
//   - streamed is a proper prefix of final → the stream missed the tail;
//     emit the missing part so streaming clients also receive the complete
//     answer, then return final;
//   - otherwise → the streamed prefix diverged; already-sent deltas cannot
//     be retracted, but final is returned as the Result text so non-stream
//     callers and conversation history stay correct.
func finalizeText(streamedText, final string, skipped int, emit func(string) error) (string, error) {
	if final == "" || len(final) <= len(streamedText) {
		if streamedText == "" {
			return final, nil
		}
		return streamedText, nil
	}
	if strings.HasPrefix(final, streamedText) {
		if err := emit(final[len(streamedText):]); err != nil {
			return "", err
		}
		return final, nil
	}
	log.Printf("[emitSnapshot] streamed text diverged from final result (streamed=%d final=%d skipped_snapshots=%d); using final", len(streamedText), len(final), skipped)
	return final, nil
}

// ResolveWSProfile computes the exact Sydney WebSocket agent, licenseType, and
// scenario parameters verified against copilot.cloud.microsoft's SydneyClient.
func ResolveWSProfile(licenseType, scenario string, workIQ bool) (agent, effLicense, effScenario string) {
	effLicense = strings.TrimSpace(licenseType)
	effScenario = strings.TrimSpace(scenario)
	if workIQ {
		agent = "work"
		if effLicense == "" || strings.EqualFold(effLicense, "Starter") || strings.EqualFold(effLicense, "Free") {
			effLicense = "Premium"
		}
		effScenario = "officeweb"
		return agent, effLicense, effScenario
	}
	agent = "web"
	if effLicense == "" {
		effLicense = "Starter"
	}
	if effScenario == "" {
		effScenario = "OfficeWebIncludedCopilot"
	}
	if effLicense == "Premium" && effScenario == "OfficeWebIncludedCopilot" {
		effScenario = "OfficeWebPaidCopilot"
	}
	return agent, effLicense, effScenario
}

func BuildWSURL(acc Account, sessionID, conversationID, requestID, licenseType, scenario string) (string, error) {
	return BuildWSURLWithOptions(acc, sessionID, conversationID, requestID, licenseType, scenario, false)
}

func BuildWSURLWithOptions(acc Account, sessionID, conversationID, requestID, licenseType, scenario string, disableMemory bool) (string, error) {
	return BuildWSURLWithProfile(acc, sessionID, conversationID, requestID, licenseType, scenario, disableMemory, false)
}

func BuildWSURLForRequest(acc Account, req Request, requestID string) (string, error) {
	return buildWSURLForRequest(wsBase, acc, req, requestID)
}

func buildWSURLForRequest(base string, acc Account, req Request, requestID string) (string, error) {
	if !isAgentRequest(req) {
		return buildWSURLWithProfile(base, acc, req.SessionID, req.ConversationID, requestID, req.LicenseType, req.Scenario, req.DisableMemory, req.FeatureFlags.WorkIQ)
	}
	if base == "" {
		base = wsBase
	}
	effLicense := strings.TrimSpace(req.LicenseType)
	if effLicense == "" || strings.EqualFold(effLicense, "Starter") || strings.EqualFold(effLicense, "Free") {
		effLicense = "Premium"
	}
	routingKey := strings.TrimSpace(acc.OID)
	if routingKey == "" {
		routingKey = requestID
	}
	agentID := strings.TrimSpace(req.Agent.ID)
	src := agentSource(req.Agent)
	v := variants + "," + agentExtraVariants
	if isAnalystAgent(req.Agent) {
		v += "," + analystExtraVariants
	}
	if isResearcherAgent(req.Agent) {
		v += "," + researcherExtraVariants
	}

	q := url.Values{}
	q.Set("chatsessionid", requestID)
	q.Set("clientrequestid", requestID)
	q.Set("XRoutingParameterSessionKey", routingKey)
	q.Set("X-SessionId", req.SessionID)
	q.Set("ConversationId", req.ConversationID)
	q.Set("access_token", acc.AccessToken)
	q.Set("variants", v)
	q.Set("source", `"officeweb"`)
	q.Set("product", "Office")
	q.Set("agentHost", "Bizchat.FullScreen")
	q.Set("licenseType", effLicense)
	q.Set("agent", "Agent")
	q.Set("scenario", "officeweb")
	q.Set("gptId", agentID+"@"+src)
	if req.DisableMemory {
		q.Set("disableMemory", "1")
	}
	q.Set("isEdu", "false")

	return fmt.Sprintf("%s/%s@%s?%s", base, acc.OID, acc.TID, q.Encode()), nil
}

func isAgentRequest(req Request) bool {
	return req.Agent != nil && strings.TrimSpace(req.Agent.ID) != ""
}

func agentSource(a *AgentTarget) string {
	if a == nil {
		return "MOS3"
	}
	if s := strings.TrimSpace(a.Source); s != "" {
		return s
	}
	return "MOS3"
}

func isAnalystAgent(a *AgentTarget) bool {
	if a == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.CompliantName), "AnalystAgent") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(a.ID)), ".diceberry")
}

func isResearcherAgent(a *AgentTarget) bool {
	if a == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.CompliantName), "ResearcherAgent") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(a.ID)), ".dr_work")
}

func isCustomEngineAgent(a *AgentTarget) bool {
	if a == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Type), "CustomEngineCopilot")
}

func BuildWSURLWithProfile(acc Account, sessionID, conversationID, requestID, licenseType, scenario string, disableMemory, workIQ bool) (string, error) {
	return buildWSURLWithProfile(wsBase, acc, sessionID, conversationID, requestID, licenseType, scenario, disableMemory, workIQ)
}

func buildWSURLWithProfile(base string, acc Account, sessionID, conversationID, requestID, licenseType, scenario string, disableMemory, workIQ bool) (string, error) {
	agent, effLicense, effScenario := ResolveWSProfile(licenseType, scenario, workIQ)
	q := url.Values{}
	q.Set("chatsessionid", requestID)
	q.Set("clientrequestid", requestID)
	q.Set("XRoutingParameterSessionKey", requestID)
	q.Set("X-SessionId", sessionID)
	q.Set("ConversationId", conversationID)
	q.Set("access_token", acc.AccessToken)
	if workIQ {
		base = wsStreamHubBase
		q.Set("variants", variants+","+streamHubExtraVariants)
	} else {
		if base == "" {
			base = wsBase
		}
		q.Set("variants", variants)
	}
	// source must keep quotes like the browser probe
	q.Set("source", `"officeweb"`)
	q.Set("product", "Office")
	q.Set("agentHost", "Bizchat.FullScreen")
	q.Set("licenseType", effLicense)
	q.Set("agent", agent)
	q.Set("scenario", effScenario)
	if disableMemory {
		q.Set("disableMemory", "1")
	}
	q.Set("isEdu", "false")

	// url.Values encodes quotes; probe used safe='",' so keep quotes unescaped-ish.
	// Gorilla/url will encode " to %22 which MS accepts.
	u := fmt.Sprintf("%s/%s@%s?%s", base, acc.OID, acc.TID, q.Encode())
	return u, nil
}

// websocketURLWithoutToken keeps pooled identity without retaining its bearer token.
func websocketURLWithoutToken(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Del("access_token")
	u.RawQuery = q.Encode()
	return u.String()
}

// downloadClient returns an HTTP client used only for fetching remote image
// attachments. It reuses the shared transport (so proxy settings apply) but
// installs a redirect guard: validateRemoteDownloadURL only inspects the
// initial URL, so without re-validation a server could 302 an approved public
// URL to http://169.254.169.254/ or an internal host and defeat the SSRF
// check. Here every redirect target is re-validated and hops are capped.
func (c *Client) downloadClient() *http.Client {
	base := c.HTTPClient
	if base == nil {
		base = http.DefaultClient
	}
	return &http.Client{
		Transport: base.Transport,
		Timeout:   base.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("attachment download: too many redirects")
			}
			return validateRemoteDownloadURL(req.URL.String())
		},
	}
}

// uploadClient returns the HTTP client used for attachment uploads. Uploads are
// bounded request/response exchanges, so they get outbound's upload deadline
// instead of the open-ended streaming client. A Client built around its own
// HTTP client (bound proxy clients, tests) keeps that client's transport,
// redirect policy and cookie jar and only gains the deadline, so proxy routing
// is unchanged.
func (c *Client) uploadClient() *http.Client {
	base := c.HTTPClient
	if base == nil {
		return outbound.UploadHTTPClient()
	}
	return &http.Client{
		Transport:     base.Transport,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       outbound.UploadClientTimeout,
	}
}

const upperHex = "0123456789ABCDEF"

// queryEscapedLen returns len(url.QueryEscape(s)) without building the result.
// QueryEscape is byte-wise, so streaming the payload in chunks produces exactly
// the same bytes as escaping the whole string.
func queryEscapedLen(s string) int {
	n := len(s)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '-', c == '_', c == '.', c == '~', c == ' ':
		default:
			n += 2
		}
	}
	return n
}

func appendQueryEscaped(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
			dst = append(dst, c)
		case c == '-', c == '_', c == '.', c == '~':
			dst = append(dst, c)
		case c == ' ':
			dst = append(dst, '+')
		default:
			dst = append(dst, '%', upperHex[c>>4], upperHex[c&15])
		}
	}
	return dst
}

// queryEscapeReader streams url.QueryEscape(s) without materialising it.
type queryEscapeReader struct {
	s   string
	off int
	buf []byte
	esc []byte
}

func (q *queryEscapeReader) Read(p []byte) (int, error) {
	for len(q.esc) == 0 {
		if q.off >= len(q.s) {
			return 0, io.EOF
		}
		end := q.off + 32<<10
		if end > len(q.s) {
			end = len(q.s)
		}
		q.buf = appendQueryEscaped(q.buf[:0], q.s[q.off:end])
		q.esc = q.buf
		q.off = end
	}
	n := copy(p, q.esc)
	q.esc = q.esc[n:]
	return n, nil
}

func (c *Client) uploadAttachments(ctx context.Context, acc Account, conversationID string, attachments []Attachment) error {
	return c.uploadAttachmentsWithScenario(ctx, acc, conversationID, "OfficeWebIncludedCopilot", attachments)
}

func (c *Client) uploadAttachmentsWithScenario(ctx context.Context, acc Account, conversationID, scenario string, attachments []Attachment) error {
	if strings.TrimSpace(scenario) == "" {
		scenario = "OfficeWebIncludedCopilot"
	}
	imageCount := 0
	for i := range attachments {
		a := &attachments[i]
		if a.Type != "image" {
			continue
		}
		imageCount++
		if imageCount > maxAttachments {
			return fmt.Errorf("too many image attachments: limit is %d", maxAttachments)
		}
		// For non-data URLs, download the image first
		imageData := a.URL
		if !strings.HasPrefix(a.URL, "data:") {
			if err := validateRemoteDownloadURL(a.URL); err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
			if err != nil {
				return fmt.Errorf("attachment %d: create request: %w", i, err)
			}
			resp, err := c.downloadClient().Do(req)
			if err != nil {
				return fmt.Errorf("attachment %d: download: %w", i, err)
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxAttachmentMiB<<20))
			resp.Body.Close()
			if err != nil {
				return fmt.Errorf("attachment %d: read body: %w", i, err)
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("attachment %d: HTTP %d", i, resp.StatusCode)
			}
			mimeType := resp.Header.Get("Content-Type")
			if mimeType == "" {
				mimeType = "image/png"
			}
			imageData = "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(body)
		}
		comma := strings.IndexByte(imageData, ',')
		if comma < 0 {
			return fmt.Errorf("invalid image data URL")
		}
		encoded := imageData[comma+1:]
		if !strings.Contains(strings.ToLower(imageData[:comma]), ";base64") {
			return fmt.Errorf("image URL is not base64")
		}
		if _, err := base64.StdEncoding.DecodeString(encoded); err != nil {
			return fmt.Errorf("decode image: %w", err)
		}
		formHead := "FileBase64=" + url.QueryEscape(imageData[:comma+1])
		formTail := "&conversationId=" + url.QueryEscape(conversationID) +
			"&optionsSets=cwcgptvsan" +
			"&optionsSets=flux_v3_gptv_enable_upload_multi_image_in_turn_wo_ch" +
			"&scenario=UploadImage"
		if c.Trace != nil {
			c.Trace(map[string]any{"stage": "upload_start", "index": i, "conversation_id": conversationID, "mime_type": a.MimeType, "base64_length": len(encoded), "token_present": acc.AccessToken != ""})
		}
		// The browser sends the complete data URL in FileBase64, including the
		// media-type prefix. UploadFile accepts this form and returns docId.
		// Live-verified 2026-08-08: UploadFile rejects multipart bodies
		// (HTTP 400 InvalidRequest); it requires x-www-form-urlencoded like
		// PyRIT's httpx client sends.
		//
		// The body is streamed rather than materialised by url.Values.Encode,
		// which would hold a second copy of the whole base64 payload. Field
		// order matches Encode's sorted-key output byte for byte.
		newBody := func() io.Reader {
			return io.MultiReader(
				strings.NewReader(formHead),
				&queryEscapeReader{s: encoded},
				strings.NewReader(formTail),
			)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://substrate.office.com/m365Copilot/UploadFile", newBody())
		if err != nil {
			return err
		}
		req.ContentLength = int64(len(formHead) + queryEscapedLen(encoded) + len(formTail))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(newBody()), nil }
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if acc.AccessToken != "" {
			req.Header.Set("Authorization", "Bearer "+acc.AccessToken)
		}
		req.Header.Set("Accept", "application/json")
		// Required by the enterprise Copilot UploadFile image-input path.
		// This feature gate is documented in the prior reverse-proxy research
		// and mirrors the PyRIT request flow.
		req.Header.Set("X-Variants", "feature.EnableImageSupportInUploadFile")
		req.Header.Set("X-Scenario", scenario)
		if strings.EqualFold(scenario, "officeweb") {
			req.Header.Set("Referer", "https://copilot.cloud.microsoft/")
		} else {
			req.Header.Set("Referer", "https://m365.cloud.microsoft/")
		}
		for k, vv := range c.HTTPHeader {
			for _, v := range vv {
				if k != "Origin" || v != "" {
					req.Header.Add(k, v)
				}
			}
		}
		resp, err := c.uploadClient().Do(req)
		if err != nil {
			log.Printf("[upload] http error: %v", err)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if readErr != nil {
			log.Printf("[upload] read error: %v", readErr)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("[upload] status %s: %s", resp.Status, strings.TrimSpace(string(data[:minInt(len(data), 500)])))
			continue
		}
		var out struct {
			DocID    string `json:"docId"`
			FileName string `json:"fileName"`
			FileType string `json:"fileType"`
			Result   struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			log.Printf("[upload] json error: %v", err)
			continue
		}
		if out.Result.Value != "Success" || out.DocID == "" {
			log.Printf("[upload] failed: %s", strings.TrimSpace(string(data)))
			continue
		}
		a.DocID = out.DocID
		a.FileType = strings.TrimPrefix(strings.ToLower(out.FileType), ".")
		// ChatHub's ImageFile annotation uses jpg for JPEG uploads.
		if a.FileType == "jpeg" {
			a.FileType = "jpg"
		}
		if a.Name == "" {
			a.Name = out.FileName
		}
		if c.Trace != nil {
			c.Trace(map[string]any{"stage": "upload_success", "doc_id": a.DocID, "file_name": a.Name, "file_type": a.FileType})
		}
	}
	return nil
}

func chatPayload(req Request, requestID string, firstTurn bool) string {
	_ = firstTurn
	locale := req.Locale
	if locale == "" {
		locale = "en-us"
	}
	tz := req.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	tzOffset := req.TimeZoneOffset
	deviceOS := req.DeviceOS
	if deviceOS == "" {
		deviceOS = "Windows"
	}
	text := toolProtocolPrompt(req.Text, req.Tools, req.ToolChoice, len(clientPlugins(req.Tools, req.MCPServerURL, req.DisableWebSearch)) > 0)
	federatedConns := req.ConnectedFederatedIDs
	if len(federatedConns) == 0 {
		federatedConns = []string{"dummyId"}
	}
	fcAny := make([]any, len(federatedConns))
	for i, id := range federatedConns {
		fcAny[i] = id
	}
	clientInfo := map[string]any{
		"clientPlatform":        "mcmcopilot-web",
		"clientAppName":         "Office",
		"clientEntrypoint":      "mcmcopilot-officeweb",
		"clientSessionId":       req.SessionID,
		"ProductCategory":       "Chat",
		"clientAppType":         "Web",
		"productEntryPoint":     "ChatPanel",
		"deviceOS":              deviceOS,
		"deviceType":            "Desktop",
		"clientPlatformVersion": "10",
	}
	message := map[string]any{
		"author":                "user",
		"attachments":           req.Attachments,
		"inputMethod":           "Keyboard",
		"text":                  text,
		"entityAnnotationTypes": []string{"People", "File", "Event", "Email", "TeamsMessage"},
		"requestId":             requestID,
		"locationInfo": map[string]any{
			"timeZoneOffset": tzOffset,
			"timeZone":       tz,
		},
		"locale":                        locale,
		"messageType":                   "Chat",
		"experienceType":                "Default",
		"adaptiveCards":                 []any{},
		"clientPreferences":             map[string]any{},
		"connectedFederatedConnections": fcAny,
		"clientInfo":                    clientInfo,
	}
	// The browser does not send an OpenAI attachments array to ChatHub. It
	// sends a file annotation after the file has been uploaded by Office.
	annotations := make([]any, 0, len(req.Attachments))
	for _, a := range req.Attachments {
		if a.Type != "image" || a.DocID == "" {
			continue
		}
		if a.Name == "" {
			a.Name = "image." + a.FileType
		}
		fileType := a.FileType
		if fileType == "" {
			fileType = strings.TrimPrefix(strings.ToLower(a.MimeType), "image/")
		}
		if fileType == "" || fileType == "image" || fileType == "*" {
			fileType = "jpg"
		}
		annotations = append(annotations, map[string]any{
			"id": a.DocID,
			"messageAnnotationMetadata": map[string]any{
				"@type": "File", "annotationType": "File",
				"fileType": fileType, "fileName": a.Name,
			},
			"messageAnnotationType": "ImageFile",
		})
	}
	if len(annotations) > 0 {
		message["messageAnnotations"] = annotations
		message["connectedFederatedConnections"] = fcAny
	}
	// Restore the old gateway's multimodal injection path. The historical
	// implementation merged imageUrl/imageBase64 directly into message rather
	// than relying solely on the newer attachments array.
	for _, a := range req.Attachments {
		if a.Type != "image" || a.URL == "" {
			continue
		}
		if strings.HasPrefix(a.URL, "data:") {
			if comma := strings.IndexByte(a.URL, ','); comma >= 0 && comma+1 < len(a.URL) {
				message["imageBase64"] = a.URL[comma+1:]
			}
		} else {
			message["imageUrl"] = a.URL
		}
		break
	}
	optionsSets := buildOptionsSetsWithOptions(req.FeatureFlags, req.DisableCodeInterpreter)
	allowedMessageTypes := []string{
		"Chat", "Suggestion", "InternalSearchQuery", "Disengaged",
		"InternalLoaderMessage", "Progress", "GeneratedCode",
		"RenderCardRequest", "AdsQuery", "SemanticSerp",
		"GenerateContentQuery", "GenerateGraphicArt", "SearchQuery",
		"ConfirmationCard", "AuthError", "DeveloperLogs",
		"TriggerPlugin", "HintInvocation", "MemoryUpdate",
		"EndOfRequest", "TriggerConfirmation", "ResumeInvokeAction",
		"ResumeUserInputRequest", "TriggerUserInputRequest",
		"EscapeHatch", "TriggerPluginAuth", "ResumePluginAuth",
		"SideBySide", "ReferencesListComplete", "SwitchRespondingEndpoint",
	}
	chatArg := map[string]any{
		"source":              "officeweb",
		"clientCorrelationId": requestID,
		"sessionId":           req.SessionID,
		"optionsSets":         optionsSets,
		"options":             map[string]any{},
		"allowedMessageTypes": allowedMessageTypes,
		"sliceIds":            []any{},
		"threadLevelGptId":    map[string]any{},
		// HAR evidence (report 01 F12): all 12 captured sessions send
		// isStartOfSession=false even on the first turn; the WS URL
		// already binds session/conversation identity.
		"isStartOfSession": false,
		"traceId":          requestID,
		"clientInfo":       clientInfo,
		"tone":             req.Tone,
		"streamingMode":    "ConciseWithPadding",
		"message":          message,

		"plugins":                   clientPlugins(req.Tools, req.MCPServerURL, req.DisableWebSearch),
		"extraExtensionParameters":  map[string]any{},
		"isSbsSupported":            true,
		"renderReferencesBehindEOS": true,
		"disconnectBehavior":        "continue",
	}
	if isAgentRequest(req) {
		src := agentSource(req.Agent)
		agentID := strings.TrimSpace(req.Agent.ID)
		chatArg["threadLevelGptId"] = map[string]any{
			"id":     agentID,
			"source": src,
		}
		var gptObj map[string]any
		if len(req.Agent.GPTIdentifier) > 0 {
			gptObj = cloneMapAny(req.Agent.GPTIdentifier)
		} else {
			gptObj = map[string]any{
				"id":     agentID,
				"source": src,
			}
			if v := strings.TrimSpace(req.Agent.Version); v != "" {
				gptObj["version"] = v
			}
		}
		chatArg["gpts"] = []any{gptObj}
		chatArg["optionsSets"] = buildAgentOptionsSets(req.Agent)
		chatArg["allowedMessageTypes"] = append(allowedMessageTypes,
			"BillingInfo", "CompleteExtension", "TriggerExtension",
			"PromotedCapabilities", "NetworkInfo",
		)
		if req.Agent.EnableWebSearch && !req.DisableWebSearch {
			chatArg["plugins"] = []any{map[string]any{"Id": "BingWebSearch", "Source": "BuiltIn"}}
		} else if isCustomEngineAgent(req.Agent) || isResearcherAgent(req.Agent) {
			delete(chatArg, "plugins")
		} else if isAnalystAgent(req.Agent) && !req.DisableWebSearch {
			chatArg["plugins"] = []any{map[string]any{"Id": "BingWebSearch", "Source": "BuiltIn"}}
		} else {
			delete(chatArg, "plugins")
		}
		if isResearcherAgent(req.Agent) {
			delete(chatArg, "tone")
		} else if strings.TrimSpace(req.Tone) == "" {
			chatArg["tone"] = defaultTone
		}
	}
	// Avalon (substrate.office.com) omits productThreadType (MOD 420272).
	// if req.FeatureFlags.WorkIQ {
	// 	chatArg["productThreadType"] = "Office"
	// }
	chat := map[string]any{
		"arguments":    []any{chatArg},
		"invocationId": "0",
		"target":       "chat",
		"type":         4,
	}
	if req.ConversationSignature != "" {
		chat["arguments"].([]any)[0].(map[string]any)["conversationSignature"] = req.ConversationSignature
	}
	if len(req.PreviousMessages) > 0 {
		chat["arguments"].([]any)[0].(map[string]any)["previousMessages"] = req.PreviousMessages
	}
	now := time.Now().UTC()
	rfc3339 := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	connStart := rfc3339(-2 * time.Second)
	userInputStart := rfc3339(-2 * time.Second)
	connEstab := rfc3339(-500 * time.Millisecond)
	userInputSubmit := rfc3339(0)
	metrics := map[string]any{
		"arguments": []any{
			map[string]any{
				"Timestamps": map[string]string{
					"ConnectionStart":       connStart,
					"UserInputStart":        userInputStart,
					"ConnectionEstablished": connEstab,
					"UserInputSubmit":       userInputSubmit,
					"RequestSent":           rfc3339(time.Millisecond),
				},
			},
		},
		"target": "Metrics",
		"type":   1,
	}
	b1, _ := json.Marshal(chat)
	b2, _ := json.Marshal(metrics)
	return string(b1) + rs + string(b2) + rs
}

func buildAgentOptionsSets(agent *AgentTarget) []any {
	opts := []any{
		"at_mention_plugins_enable",
		"enable_confirmation_interstitial",
		"enable_plugin_auth_interstitial",
		"enable_request_response_interstitials",
		"enable_response_action_processing",
		"enterprise_flux_image",
		"enterprise_flux_web",
		"enterprise_flux_work",
		"enterprise_toolbox_with_skdsstore",
		"enterprise_pagination_support",
		"search_result_progress_messages_with_search_queries",
		"enable_search_result_progress_messages",
		"flux_v3_gptv_enable_upload_multi_image_in_turn_wo_ch",
		"rich_responses",
		"gptvnorm2048",
		"enterprise_flux_work_code_interpreter",
		"cwc_code_interpreter_citation_fix",
		"code_interpreter_interactive_charts",
		"enterprise_code_interpreter_citation_fix",
		"cwc_code_interpreter_interactive_charts_inline_image",
		"code_interpreter_matplotlib_patching",
		"enable_batch_token_processing",
		"disable_cea_message_listener",
		"update_textdoc_response_after_streaming",
		"deepleo_networking_timeout_10minutes_canmore",
		"enable_selective_url_redaction",
		"agent_recommendations",
		"enable_inferred_memory_read",
		"flux_v3_references",
		"flux_v3_references_entities",
		"flux_v3_references_ci",
		"add_filestore_filetype",
		"cwc_code_interpreter_citation_sourceannotations",
		"cwc_code_interpreter",
		"cdxcwc_code_interpreter_hallucinated_url_filter",
		"flux_v3_image_gen_enable_dimensions",
		"flux_v3_image_gen_enable_non_watermarked_storage",
		"flux_v3_image_gen_enable_icon_dimensions",
		"flux_v3_image_gen_enable_system_text_with_params",
		"flux_v3_image_gen_enable_designer_dimensions_meta_prompting_in_system_prompts",
		"flux_v3_image_gen_enable_story",
		"bizchat_enable_federated_connectors",
		"pages_citations",
		"pages_citations_multiturn",
	}
	if isAnalystAgent(agent) {
		opts = append(opts, "enable_enterprisedeepleo_improved_networking")
	}
	return opts
}

func cloneMapAny(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneValueAny(v)
	}
	return out
}

func cloneValueAny(v any) any {
	switch z := v.(type) {
	case map[string]any:
		return cloneMapAny(z)
	case []any:
		cp := make([]any, len(z))
		for i, item := range z {
			cp[i] = cloneValueAny(item)
		}
		return cp
	default:
		return v
	}
}

var (
	sensitiveCardKeySubstrings = []string{
		"token",
		"secret",
		"password",
		"authorization",
		"cookie",
		"apikey",
		"api_key",
		"credential",
		"bearer",
		"assertion",
		"signature",
		"sessionkey",
		"vault",
	}
	cardJWTRegex             = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
	sensitiveCardQueryParams = regexp.MustCompile(`(?i)([?&])(access_token|token|code|sig|client_secret|api_key|key)=([^&#\s"'<>)]*)`)
)

func isSensitiveCardKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	k := strings.ToLower(trimmed)
	if k == "" {
		return false
	}
	kNorm := strings.ReplaceAll(strings.ReplaceAll(k, "-", ""), "_", "")
	for _, sub := range sensitiveCardKeySubstrings {
		if strings.Contains(k, sub) || strings.Contains(kNorm, sub) {
			return true
		}
	}
	if k == "sig" ||
		strings.Contains(k, "_sig") ||
		strings.Contains(k, "sig_") ||
		strings.Contains(k, "-sig") ||
		strings.Contains(k, "sig-") ||
		strings.HasPrefix(k, "sig") && len(trimmed) > 3 && trimmed[3] >= 'A' && trimmed[3] <= 'Z' ||
		strings.HasSuffix(trimmed, "Sig") {
		return true
	}
	return false
}

func redactCardString(s string) string {
	if s == "" {
		return s
	}
	out := cardJWTRegex.ReplaceAllString(s, "[REDACTED]")
	out = sensitiveCardQueryParams.ReplaceAllString(out, "${1}${2}=[REDACTED]")
	return out
}

func safeCardHTTPURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return ""
	}
	return redactCardString(u)
}

func sanitizeCardMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		if isSensitiveCardKey(k) {
			continue
		}
		out[k] = sanitizeCardValue(v)
	}
	return out
}

func sanitizeCardValue(v any) any {
	if v == nil {
		return nil
	}
	switch z := v.(type) {
	case string:
		return redactCardString(z)
	case map[string]any:
		return sanitizeCardMap(z)
	case []any:
		cp := make([]any, len(z))
		for i, item := range z {
			cp[i] = sanitizeCardValue(item)
		}
		return cp
	case []map[string]any:
		cp := make([]any, len(z))
		for i, item := range z {
			cp[i] = sanitizeCardMap(item)
		}
		return cp
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice:
			if rv.IsNil() {
				return v
			}
			cp := make([]any, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				cp[i] = sanitizeCardValue(rv.Index(i).Interface())
			}
			return cp
		case reflect.Map:
			if rv.IsNil() || rv.Type().Key().Kind() != reflect.String {
				return v
			}
			out := make(map[string]any, rv.Len())
			iter := rv.MapRange()
			for iter.Next() {
				k := iter.Key().String()
				if isSensitiveCardKey(k) {
					continue
				}
				out[k] = sanitizeCardValue(iter.Value().Interface())
			}
			return out
		default:
			return v
		}
	}
}

func isInteractiveMessageType(mt string) bool {
	switch mt {
	case "ConfirmationCard", "TriggerConfirmation", "TriggerPluginAuth", "TriggerUserInputRequest", "RenderCardRequest":
		return true
	default:
		return false
	}
}

func interactiveCardKind(mt string) string {
	switch mt {
	case "TriggerPluginAuth":
		return "auth"
	case "ConfirmationCard", "TriggerConfirmation":
		return "confirmation"
	case "TriggerUserInputRequest":
		return "user_input"
	default:
		return "adaptive_card"
	}
}

func interactiveCardDedupKey(c InteractiveCard) string {
	return c.Kind + "|" + c.MessageType + "|" + c.Title + "|" + c.BodyText + "|" + c.AuthURL
}

func extractAdaptiveCardBody(ac map[string]any) map[string]any {
	if ac == nil {
		return nil
	}
	if body, ok := ac["body"].(map[string]any); ok {
		return body
	}
	if content, ok := ac["content"].(map[string]any); ok {
		return content
	}
	if s, ok := ac["body"].(string); ok && strings.HasPrefix(strings.TrimSpace(s), "{") {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			return parsed
		}
	}
	if s, ok := ac["content"].(string); ok && strings.HasPrefix(strings.TrimSpace(s), "{") {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			return parsed
		}
	}
	return ac
}

func collectAdaptiveCardText(v any, out *[]string) {
	switch z := v.(type) {
	case []any:
		for _, item := range z {
			collectAdaptiveCardText(item, out)
		}
	case map[string]any:
		if typ, _ := z["type"].(string); strings.EqualFold(typ, "TextBlock") {
			if txt, _ := z["text"].(string); strings.TrimSpace(txt) != "" {
				*out = append(*out, strings.TrimSpace(txt))
			}
		}
		for _, key := range []string{"body", "items", "columns", "card", "content"} {
			if child, ok := z[key]; ok {
				collectAdaptiveCardText(child, out)
			}
		}
	}
}

func findAdaptiveCardTitle(v any) string {
	switch z := v.(type) {
	case []any:
		for _, item := range z {
			if t := findAdaptiveCardTitle(item); t != "" {
				return t
			}
		}
	case map[string]any:
		if t, _ := z["title"].(string); strings.TrimSpace(t) != "" {
			if typ, _ := z["type"].(string); !strings.HasPrefix(typ, "Action.") {
				return strings.TrimSpace(t)
			}
		}
		if typ, _ := z["type"].(string); strings.EqualFold(typ, "TextBlock") {
			weight, _ := z["weight"].(string)
			size, _ := z["size"].(string)
			if strings.EqualFold(weight, "Bolder") || strings.EqualFold(size, "Large") || strings.EqualFold(size, "ExtraLarge") || strings.EqualFold(size, "Medium") {
				if txt, _ := z["text"].(string); strings.TrimSpace(txt) != "" {
					return strings.TrimSpace(txt)
				}
			}
		}
		for _, key := range []string{"body", "items", "columns", "card", "content"} {
			if child, ok := z[key]; ok {
				if t := findAdaptiveCardTitle(child); t != "" {
					return t
				}
			}
		}
	}
	return ""
}

func extractCardAuthURL(v any) string {
	if z, ok := v.(map[string]any); ok {
		if actions, ok := z["actions"].([]any); ok {
			if u := extractCardAuthURL(actions); u != "" {
				return u
			}
		}
	}
	switch z := v.(type) {
	case []any:
		for _, item := range z {
			if u := extractCardAuthURL(item); u != "" {
				return u
			}
		}
	case map[string]any:
		for _, key := range []string{"authUrl", "consentUrl", "authURL", "consentURL"} {
			if raw, _ := z[key].(string); raw != "" {
				if u := safeCardHTTPURL(raw); u != "" {
					return u
				}
			}
		}
		if typ, _ := z["type"].(string); strings.EqualFold(typ, "Action.OpenUrl") {
			if raw, _ := z["url"].(string); raw != "" {
				if u := safeCardHTTPURL(raw); u != "" {
					return u
				}
			}
		}
		if raw, _ := z["url"].(string); raw != "" {
			if u := safeCardHTTPURL(raw); u != "" {
				return u
			}
		}
		keys := make([]string, 0, len(z))
		for k := range z {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if u := extractCardAuthURL(z[k]); u != "" {
				return u
			}
		}
	}
	return ""
}

func hasInteractiveAdaptiveCardContent(v any) bool {
	switch z := v.(type) {
	case []any:
		for _, item := range z {
			if hasInteractiveAdaptiveCardContent(item) {
				return true
			}
		}
	case map[string]any:
		if actions, ok := z["actions"].([]any); ok && len(actions) > 0 {
			return true
		}
		if typ, _ := z["type"].(string); strings.HasPrefix(typ, "Action.") || strings.HasPrefix(typ, "Input.") {
			return true
		}
		for _, key := range []string{"authUrl", "consentUrl"} {
			if u, _ := z[key].(string); strings.TrimSpace(u) != "" {
				return true
			}
		}
		for _, key := range []string{"body", "items", "columns", "card", "content"} {
			if child, ok := z[key]; ok && hasInteractiveAdaptiveCardContent(child) {
				return true
			}
		}
	}
	return false
}

func extractInteractiveCard(m map[string]any) (InteractiveCard, bool) {
	if m == nil {
		return InteractiveCard{}, false
	}
	mt, _ := m["messageType"].(string)
	isTypedInteractive := isInteractiveMessageType(mt)
	rawCards, _ := m["adaptiveCards"].([]any)

	if !isTypedInteractive && len(rawCards) == 0 {
		return InteractiveCard{}, false
	}

	plainText, _ := m["text"].(string)
	var title string
	var textParts []string
	var authURL string
	hasInteractive := isTypedInteractive

	for _, rc := range rawCards {
		cardMap, ok := rc.(map[string]any)
		if !ok {
			continue
		}
		payload := extractAdaptiveCardBody(cardMap)
		if !hasInteractive && hasInteractiveAdaptiveCardContent(payload) {
			hasInteractive = true
		}
		if title == "" {
			title = findAdaptiveCardTitle(payload)
		}
		collectAdaptiveCardText(payload, &textParts)
		if authURL == "" {
			authURL = extractCardAuthURL(payload)
		}
	}

	if !hasInteractive {
		return InteractiveCard{}, false
	}

	bodyText := strings.Join(textParts, "\n")
	if bodyText == "" {
		bodyText = strings.TrimSpace(plainText)
	}
	if title == "" {
		if t, _ := m["title"].(string); strings.TrimSpace(t) != "" {
			title = strings.TrimSpace(t)
		}
	}
	if authURL == "" {
		authURL = extractCardAuthURL(m)
	}

	return InteractiveCard{
		Kind:        interactiveCardKind(mt),
		MessageType: mt,
		Title:       redactCardString(title),
		BodyText:    redactCardString(bodyText),
		AuthURL:     authURL,
		Raw:         sanitizeCardMap(m),
	}, true
}

// SummarizeInteractiveCards formats interactive card metadata into a plain
// fallback text summary when upstream returns cards without assistant text.
func SummarizeInteractiveCards(cards []InteractiveCard) string {
	return summarizeInteractiveCards(cards)
}

func summarizeInteractiveCards(cards []InteractiveCard) string {
	parts := make([]string, 0, len(cards))
	for _, c := range cards {
		label := c.Kind
		if c.MessageType != "" {
			label = c.MessageType
		}
		var seg string
		switch {
		case c.Title != "" && c.BodyText != "" && !strings.Contains(c.BodyText, c.Title):
			seg = c.Title + ": " + c.BodyText
		case c.BodyText != "":
			seg = c.BodyText
		case c.Title != "":
			seg = c.Title
		default:
			seg = "[" + label + "]"
		}
		if c.AuthURL != "" && !strings.Contains(seg, c.AuthURL) {
			seg += " (" + c.AuthURL + ")"
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "\n")
}

func buildOptionsSets(flags FeatureFlags) []any {
	return buildOptionsSetsWithOptions(flags, false)
}

func buildOptionsSetsWithOptions(flags FeatureFlags, disableCodeInterpreter bool) []any {
	var optionsSets []any
	if flags.WorkIQ {
		optionsSets = []any{
			"enterprise_flux_web",
			"enterprise_flux_work",
			"enable_request_response_interstitials",
			"enterprise_flux_image",
			"enterprise_toolbox_with_skdsstore",
			"enterprise_toolbox_with_skdsstore_search_message_extensions",
			"enable_ME_auth_interstitial",
			"teams_action_message_extensions_enable",
			"enable_confirmation_interstitial",
			"enable_plugin_auth_interstitial",
			"enable_response_action_processing",
			"teams_search_me_annotation_card_json_enable",
			"enterprise_flux_work_gptv",
		}
		if !disableCodeInterpreter {
			optionsSets = append(optionsSets, "enterprise_flux_work_code_interpreter")
		}
		optionsSets = append(optionsSets,
			"at_mention_plugins_enable",
			"enable_image_logging_gptv_compliant",
			"imglogcwcgptv",
			"evaluation_data_extension",
		)
		if !disableCodeInterpreter {
			optionsSets = append(optionsSets,
				"code_interpreter_matplotlib_patching",
				"code_interpreter_interactive_charts",
				"cwc_code_interpreter_citation_fix",
				"enterprise_code_interpreter_citation_fix",
				"cwc_code_interpreter_interactive_charts_inline_image",
			)
		}
		optionsSets = append(optionsSets,
			"enterprise_pagination_support",
			"search_result_progress_messages_with_search_queries",
			"update_textdoc_response_after_streaming",
			"deepleo_networking_timeout_10minutes_canmore",
			"enable_batch_token_processing",
			"disable_cea_message_listener",
			"enable_selective_url_redaction",
			"agent_recommendations",
			"rich_responses",
			"gptvnorm2048",
			"bizchat_enable_federated_connectors",
			"enterprise_flux_smartname_early_message",
		)
		if flags.MemoryV2 {
			optionsSets = append(optionsSets, "update_memory_plugin", "add_custom_instructions")
		}
	} else {
		optionsSets = []any{
			"search_result_progress_messages_with_search_queries",
			"update_textdoc_response_after_streaming",
			"deepleo_networking_timeout_10minutes_canmore",
			"cwc_flux_image",
			"cwcfluxgptv",
			"flux_v3_gptv_enable_upload_multi_image_in_turn_wo_ch",
			"gptvnorm2048",
			"cwc_fileupload_odb",
		}
		if !disableCodeInterpreter {
			optionsSets = append(optionsSets,
				"cwc_code_interpreter",
				"cwc_code_interpreter_amsfix",
				"cwc_code_interpreter_citation_fix",
				"code_interpreter_interactive_charts",
				"cwc_code_interpreter_interactive_charts_inline_image",
				"code_interpreter_matplotlib_patching",
			)
		}
		if flags.MemoryV2 {
			optionsSets = append(optionsSets, "update_memory_plugin", "add_custom_instructions")
		}
		optionsSets = append(optionsSets,
			"cwc_flux_v3",
			"flux_v3_progress_messages",
			"enable_batch_token_processing",
			"enable_gg_gpt",
			"flux_v3_references",
			"flux_v3_references_entities",
			"flux_v3_references_ci",
			"add_filestore_filetype",
		)
		if !disableCodeInterpreter {
			optionsSets = append(optionsSets,
				"cwc_code_interpreter_citation_sourceannotations",
				"cdxcwc_code_interpreter_hallucinated_url_filter",
			)
		}
		optionsSets = append(optionsSets,
			"flux_v3_image_gen_enable_dimensions",
			"flux_v3_image_gen_enable_non_watermarked_storage",
			"flux_v3_image_gen_enable_icon_dimensions",
			"flux_v3_image_gen_enable_system_text_with_params",
			"flux_v3_image_gen_enable_designer_dimensions_meta_prompting_in_system_prompts",
			"flux_v3_image_gen_enable_story",
			"rich_responses")
	}
	// Commented out: these optionsSets strings are not recognized by M365 Copilot upstream
	// (or already hardcoded in URL variants for feature.enableCodeCanvas).
	// if flags.DeepWork {
	// 	optionsSets = append(optionsSets, "enable_deep_work")
	// }
	// if flags.ComputerUse {
	// 	optionsSets = append(optionsSets, "enable_computer_use")
	// }
	// if flags.RealtimeVoice {
	// 	optionsSets = append(optionsSets, "enable_realtime_voice")
	// }
	// if flags.SystemPromptOverride {
	// 	optionsSets = append(optionsSets, "enable_system_prompt_override")
	// }
	// if flags.DesignerImageGen4o {
	// 	optionsSets = append(optionsSets, "enable_designer_image_gen_4o")
	// }
	// if flags.CodeCanvas {
	// 	optionsSets = append(optionsSets, "feature.enableCodeCanvas")
	// }
	// if flags.SydneyReconnect {
	// 	optionsSets = append(optionsSets, "enable_sydney_reconnect")
	// }
	return optionsSets
}

// parseReference 解析单条引用。HAR 报告 05 §4.1 证实标题/摘要/来源实际
// 藏在 displayData.content 这个转义 JSON 字符串里（键名大小写混用），
// 仅读顶层字段会得到空 Title/Snippet。
func parseReference(rm map[string]any) Reference {
	ref := Reference{}
	if tl, ok := rm["targetLink"].(string); ok {
		ref.TargetLink = tl
	}
	if pdn, ok := rm["providerDisplayName"].(string); ok {
		ref.ProviderDisplayName = pdn
	}
	if t, ok := rm["title"].(string); ok {
		ref.Title = t
	}
	if s, ok := rm["snippet"].(string); ok {
		ref.Snippet = s
	}
	if lud, ok := rm["lastUpdatedDate"].(string); ok {
		ref.LastUpdatedDate = lud
	}
	if cr, ok := rm["citationRefId"].(string); ok {
		ref.CitationRefID = cr
	}
	if dd, ok := rm["displayData"].(map[string]any); ok {
		if content, ok := dd["content"].(string); ok && content != "" {
			var inner struct {
				Title               string `json:"Title"`
				Snippet             string `json:"snippet"`
				ProviderDisplayName string `json:"providerDisplayName"`
				LastUpdatedDate     string `json:"lastUpdatedDate"`
				CitationRefID       string `json:"citationRefId"`
			}
			if json.Unmarshal([]byte(content), &inner) == nil {
				if ref.Title == "" {
					ref.Title = inner.Title
				}
				if ref.Snippet == "" {
					ref.Snippet = inner.Snippet
				}
				if ref.ProviderDisplayName == "" {
					ref.ProviderDisplayName = inner.ProviderDisplayName
				}
				if ref.LastUpdatedDate == "" {
					ref.LastUpdatedDate = inner.LastUpdatedDate
				}
				if ref.CitationRefID == "" {
					ref.CitationRefID = inner.CitationRefID
				}
			}
		}
	}
	return ref
}

func parseSuggestedResponse(m map[string]any) SuggestedResponse {
	ct, _ := m["commandText"].(string)
	t, _ := m["text"].(string)
	sc, _ := m["suggestionCategory"].(string)
	co, _ := m["contentOrigin"].(string)
	ht, _ := m["hiddenText"].(string)
	mid, _ := m["messageId"].(string)
	author, _ := m["author"].(string)
	ca, _ := m["createdAt"].(string)
	mt, _ := m["messageType"].(string)
	off, _ := m["offense"].(string)
	return SuggestedResponse{
		CommandText: ct, Text: t, SuggestionCategory: sc, ContentOrigin: co,
		HiddenText: ht, MessageID: mid, Author: author, CreatedAt: ca,
		MessageType: mt, Offense: off,
	}
}

var (
	citeOpen      = string([]rune{0xE200}) + "cite" + string([]rune{0xE202})
	citeStartRune = string([]rune{0xE200})
	citeClose     = string([]rune{0xE201})
)

func StripCitationMarkers(text string, refs map[string]Reference) (string, []string) {
	if !strings.Contains(text, citeOpen) {
		return text, nil
	}
	var urls []string
	var b strings.Builder
	for {
		i := strings.Index(text, citeOpen)
		if i < 0 {
			b.WriteString(text)
			break
		}
		b.WriteString(text[:i])
		after := text[i+len(citeOpen):]
		j := strings.Index(after, citeClose)
		if j < 0 {
			b.WriteString(text[i:])
			break
		}
		refID := after[:j]
		text = after[j+len(citeClose):]
		if ref, ok := refs[refID]; ok && ref.TargetLink != "" {
			urls = append(urls, ref.TargetLink)
		}
	}
	return b.String(), urls
}

// stripPrivateCitationMarkersStream removes complete private-use citation blocks
// (\uE200...\uE201) from a streaming fragment and holds back any incomplete
// marker prefix starting with \uE200 until the closing \uE201 arrives.
func stripPrivateCitationMarkersStream(pending string) (string, string) {
	if pending == "" || !strings.Contains(pending, citeStartRune) {
		return pending, ""
	}
	var b strings.Builder
	for {
		i := strings.Index(pending, citeStartRune)
		if i < 0 {
			b.WriteString(pending)
			return b.String(), ""
		}
		b.WriteString(pending[:i])
		after := pending[i+len(citeStartRune):]
		j := strings.Index(after, citeClose)
		if j < 0 {
			return b.String(), pending[i:]
		}
		pending = after[j+len(citeClose):]
	}
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func lenticularLabel(key, title string) string {
	label := strings.TrimSpace(key)
	if len(label) > 7 && label[len(label)-7] == '-' {
		allHex := true
		for i := len(label) - 6; i < len(label); i++ {
			if !isHexByte(label[i]) {
				allHex = false
				break
			}
		}
		if allHex {
			label = strings.TrimSpace(label[:len(label)-7])
		}
	}
	if label != "" {
		return label
	}
	if t := strings.TrimSpace(title); t != "" {
		return t
	}
	return strings.TrimSpace(key)
}

// CleanAndResolveStreamHubText removes leaked private-use citation markers
// (\uE200...\uE201), rewrites symbolic Markdown file links like
// [label](turn1file2) to their resolved SharePoint/OneDrive targetLink, and
// expands StreamHub lenticular reference placeholders like
// 【Download report.xlsx-9ffe54】 or 【1-ba4217】 to Markdown links.
func CleanAndResolveStreamHubText(text string, refs map[string]Reference) (string, []Reference) {
	if text == "" {
		return "", nil
	}
	cleaned, hold := stripPrivateCitationMarkersStream(text)
	if hold != "" {
		// Unclosed stray \uE200 marker at end of finalized text: drop only the
		// private-use prefix if it begins with citeOpen, otherwise drop the
		// dangling control rune so callers never see \uE200.
		if !strings.HasPrefix(hold, citeOpen) {
			cleaned += strings.TrimPrefix(hold, citeStartRune)
		}
	}
	if len(refs) == 0 {
		return cleaned, nil
	}
	byRefID := make(map[string]Reference)
	refIDKeys := make([]string, 0, len(refs))
	mapKeys := make([]string, 0, len(refs))
	for k, ref := range refs {
		if strings.TrimSpace(ref.TargetLink) == "" {
			continue
		}
		mapKeys = append(mapKeys, k)
		cid := strings.TrimSpace(ref.CitationRefID)
		if cid == "" {
			continue
		}
		if _, exists := byRefID[cid]; !exists {
			byRefID[cid] = ref
			refIDKeys = append(refIDKeys, cid)
		}
	}
	sort.Strings(refIDKeys)
	sort.Strings(mapKeys)

	var resolved []Reference
	for _, cid := range refIDKeys {
		ref := byRefID[cid]
		needle := "](" + cid + ")"
		if strings.Contains(cleaned, needle) {
			cleaned = strings.ReplaceAll(cleaned, needle, "]("+ref.TargetLink+")")
			resolved = append(resolved, ref)
		}
	}
	for _, k := range mapKeys {
		ref := refs[k]
		needle := "【" + k + "】"
		if strings.Contains(cleaned, needle) {
			label := lenticularLabel(k, ref.Title)
			cleaned = strings.ReplaceAll(cleaned, needle, "["+label+"]("+ref.TargetLink+")")
			rCopy := ref
			rCopy.CitationRefID = k
			if strings.TrimSpace(rCopy.Title) == "" {
				rCopy.Title = label
			}
			resolved = append(resolved, rCopy)
		}
	}
	return cleaned, resolved
}
