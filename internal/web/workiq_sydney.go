package web

import (
	"net/http"
	"os"
	"strings"

	"m365-copilot2api/internal/chathub"
)

const workIQHeaderName = "X-M365-Work-IQ"

// parseRequestedModelMode strips optional "copilot-365/" provider prefix and
// explicit Work IQ mode suffixes:
//   - "workiq" or "<model>-workiq" -> canonical model + explicit Work IQ ON
//   - "<model>-web" or "<model>-noworkiq" -> canonical model + explicit Work IQ OFF
//
// Returns (canonical, workIQOverride, hasOverride).
func parseRequestedModelMode(raw string) (canonical string, workIQOverride bool, hasOverride bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, false
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "copilot-365/") {
		s = strings.TrimSpace(s[len("copilot-365/"):])
		low = strings.ToLower(s)
	}
	if low == "workiq" {
		return "auto", true, true
	}
	if strings.HasSuffix(low, "-workiq") {
		base := strings.TrimSpace(s[:len(s)-len("-workiq")])
		if base == "" {
			return "auto", true, true
		}
		return base, true, true
	}
	for _, suffix := range []string{"-web", "-noworkiq"} {
		if strings.HasSuffix(low, suffix) {
			base := strings.TrimSpace(s[:len(s)-len(suffix)])
			if base != "" {
				return base, false, true
			}
		}
	}
	return s, false, false
}

// normalizeRequestedModel strips optional "copilot-365/" provider prefix and
// explicit mode suffixes ("-workiq", "-web", "-noworkiq"; mapping bare
// "workiq" -> "auto"), returning the canonical model ID and whether the model
// name explicitly requested Work IQ.
func normalizeRequestedModel(raw string) (canonical string, explicitWorkIQ bool) {
	canonical, override, hasOverride := parseRequestedModelMode(raw)
	return canonical, hasOverride && override
}

func parseBoolHeader(v string) (val bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// resolveWorkIQEnabled determines whether native Sydney Work IQ (agent=work)
// should be enabled for a request, in priority order:
//  1. X-M365-Work-IQ header (1/true/yes/on -> true, 0/false/no/off -> false)
//  2. metadata.work_iq boolean in the request body
//  3. Explicit model suffix ("-workiq"/"workiq" -> true, "-web"/"-noworkiq" -> false)
//  4. Global cfg.EnableWorkIQ (applies to ALL models without an explicit override)
func resolveWorkIQEnabled(r *http.Request, body *oaiReq, cfg runtimeSettings) bool {
	if r != nil {
		if v, ok := parseBoolHeader(r.Header.Get(workIQHeaderName)); ok {
			return v
		}
	}
	if body != nil && body.Metadata != nil && body.Metadata.WorkIQ != nil {
		return *body.Metadata.WorkIQ
	}
	if body != nil {
		if _, override, hasOverride := parseRequestedModelMode(body.Model); hasOverride {
			return override
		}
	}
	return cfg.EnableWorkIQ
}

func (s *Server) runtimeConfig() runtimeSettings {
	if s != nil && s.settings != nil {
		return s.settings.get()
	}
	return defaultRuntimeSettings()
}

func (s *Server) featureFlagsWithWorkIQ(workIQ bool) chathub.FeatureFlags {
	flags := s.featureFlags()
	flags.WorkIQ = workIQ
	return flags
}

func fastWorkIQRouterEnabled(cfg runtimeSettings) bool {
	if raw, ok := os.LookupEnv("M365_FAST_WORKIQ_ROUTER"); ok {
		if v, parsed := parseBoolHeader(raw); parsed {
			return v
		}
	}
	return !cfg.DisableFastWorkIQRouter
}

// sameFamilyFastRouterCandidates maps heavy reasoning tones to their
// same-family non-reasoning fast sibling tones for ephemeral Work IQ
// pre-flight tool routing. Final StreamHub answers still use the full
// requested tone.
func sameFamilyFastRouterCandidates(tone string) []string {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "gpt_62_sol_reasoning", "gpt_62_reasoning", "gpt_62_astra_reasoning":
		return []string{"Gpt_62_Chat"}
	case "gpt_6_sol_reasoning", "gpt_6_reasoning", "gpt_6_astra_reasoning", "gpt_61_sol_reasoning":
		return []string{"Gpt_6_Sol_Chat", "Gpt_62_Chat"}
	case "gpt_5_6_reasoning", "gpt_5_5_reasoning":
		return []string{"Gpt_5_5_Chat"}
	case "gpt_5_4_reasoning":
		return []string{"Gpt_5_4_Chat"}
	case "gpt_5_3_reasoning":
		return []string{"Gpt_5_3_Chat"}
	case "gpt_5_2_reasoning":
		return []string{"Gpt_5_2_Chat"}
	case "claude_sonnet_reasoning", "claude_opus":
		return []string{"Claude_Sonnet"}
	case "reasoning":
		return []string{"Chat"}
	case "grok_reasoning":
		return []string{"Grok_Auto"}
	default:
		return nil
	}
}

// webInlineUsesPreFlightRouter reports tones whose strict upstream guardrails
// reject text-embedded inline streaming tool prompts (e.g. Gpt_62_Sol_Reasoning).
// Routing those turns through an entitled same-family non-reasoning pre-flight
// router keeps tool calling reliable while final answers still use full reasoning.
func webInlineUsesPreFlightRouter(tone string) bool {
	return strings.EqualFold(strings.TrimSpace(tone), "Gpt_62_Sol_Reasoning")
}

// fastWorkIQRouterTone selects an entitled same-family non-reasoning tone for
// ephemeral Work IQ pre-flight tool routing, falling back to requestedTone
// whenever disabled, unmapped, or not entitled on the active account.
func (s *Server) fastWorkIQRouterTone(requestedTone, accountID string) string {
	cfg := s.runtimeConfig()
	if !fastWorkIQRouterEnabled(cfg) {
		return requestedTone
	}
	candidates := sameFamilyFastRouterCandidates(requestedTone)
	if len(candidates) == 0 {
		return requestedTone
	}
	for _, candidate := range candidates {
		scope := modelToneAccountScope(s, candidate)
		if scope == nil || (accountID != "" && scope[accountID]) {
			return candidate
		}
	}
	return requestedTone
}
