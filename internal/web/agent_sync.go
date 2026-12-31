package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"m365-copilot2api/internal/auth"
)

var agentSlugSeparator = regexp.MustCompile(`[^a-z0-9]+`)

type discoveredAgent struct {
	GPTID                  string         `json:"gptId"`
	Source                 string         `json:"source,omitempty"`
	Version                string         `json:"version,omitempty"`
	Type                   string         `json:"type,omitempty"`
	Name                   string         `json:"name,omitempty"`
	DisplayName            string         `json:"displayName,omitempty"`
	Description            string         `json:"description,omitempty"`
	DeveloperName          string         `json:"developerName,omitempty"`
	IsOwner                bool           `json:"isOwner,omitempty"`
	IsPinned               bool           `json:"isPinned,omitempty"`
	IsHidden               bool           `json:"isHidden,omitempty"`
	AcquisitionState       string         `json:"acquisitionState,omitempty"`
	BuilderName            string         `json:"builderName,omitempty"`
	AppKind                string         `json:"appKind,omitempty"`
	SchemaName             string         `json:"schemaName,omitempty"`
	Environment            string         `json:"environment,omitempty"`
	CompliantAgentName     string         `json:"compliantAgentName,omitempty"`
	IsStreamHubEligible    bool           `json:"isStreamHubEligible,omitempty"`
	RequiredClientFeatures []string       `json:"requiredClientFeatures,omitempty"`
	GPTIdentifier          map[string]any `json:"gptIdentifier,omitempty"`
	Path                   string         `json:"path,omitempty"`
	LastUsedTime           string         `json:"lastUsedTime,omitempty"`
}

type agentRegistrySnapshot struct {
	Accounts  map[string][]discoveredAgent `json:"accounts"`
	Slugs     map[string]string            `json:"slugs"` // gptId -> persistent slug
	UpdatedAt time.Time                    `json:"updatedAt,omitempty"`
}

type resolvedAgent struct {
	GPTID                  string         `json:"gptId"`
	Source                 string         `json:"source,omitempty"`
	Version                string         `json:"version,omitempty"`
	Type                   string         `json:"type,omitempty"`
	Name                   string         `json:"name,omitempty"`
	DisplayName            string         `json:"displayName,omitempty"`
	Slug                   string         `json:"slug"`
	MCPToolName            string         `json:"mcpToolName"`
	ModelID                string         `json:"modelId"`
	Description            string         `json:"description,omitempty"`
	DeveloperName          string         `json:"developerName,omitempty"`
	IsOwner                bool           `json:"isOwner,omitempty"`
	AcquisitionState       string         `json:"acquisitionState,omitempty"`
	SchemaName             string         `json:"schemaName,omitempty"`
	Environment            string         `json:"environment,omitempty"`
	BuilderName            string         `json:"builderName,omitempty"`
	CompliantAgentName     string         `json:"compliantAgentName,omitempty"`
	IsStreamHubEligible    bool           `json:"isStreamHubEligible,omitempty"`
	RequiredClientFeatures []string       `json:"requiredClientFeatures,omitempty"`
	GPTIdentifier          map[string]any `json:"gptIdentifier,omitempty"`
	EnableWebSearch        bool           `json:"enableWebSearch,omitempty"`
	Callable               bool           `json:"callable"`
	Pinned                 bool           `json:"pinned,omitempty"`
	Manual                 bool           `json:"manual,omitempty"`
	AccountIDs             []string       `json:"accountIds,omitempty"`
	LastUsedTime           string         `json:"lastUsedTime,omitempty"`
}

type agentSyncResult struct {
	SyncedAccounts   int `json:"synced_accounts"`
	FailedAccounts   int `json:"failed_accounts"`
	DiscoveredAgents int `json:"discovered_agents"`
	CallableAgents   int `json:"callable_agents"`
}

func cloneAny(v any) any {
	switch node := v.(type) {
	case map[string]any:
		return cloneMapAny(node)
	case []any:
		dst := make([]any, len(node))
		for i, elem := range node {
			dst[i] = cloneAny(elem)
		}
		return dst
	default:
		return v
	}
}

func cloneMapAny(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneAny(v)
	}
	return dst
}

func cloneDiscoveredAgent(src discoveredAgent) discoveredAgent {
	dst := src
	if len(src.RequiredClientFeatures) > 0 {
		dst.RequiredClientFeatures = append([]string(nil), src.RequiredClientFeatures...)
	}
	dst.GPTIdentifier = cloneMapAny(src.GPTIdentifier)
	return dst
}

func cloneAgentRegistrySnapshot(src agentRegistrySnapshot) agentRegistrySnapshot {
	dst := agentRegistrySnapshot{
		Accounts:  make(map[string][]discoveredAgent, len(src.Accounts)),
		Slugs:     make(map[string]string, len(src.Slugs)),
		UpdatedAt: src.UpdatedAt,
	}
	for accountID, agents := range src.Accounts {
		copied := make([]discoveredAgent, len(agents))
		for i, agent := range agents {
			copied[i] = cloneDiscoveredAgent(agent)
		}
		dst.Accounts[accountID] = copied
	}
	for gptID, slug := range src.Slugs {
		dst.Slugs[gptID] = slug
	}
	return dst
}

func (s *settingsStore) agentRegistrySnapshot() agentRegistrySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.agentRegistryLoaded {
		s.agentRegistryLoaded = true
		if s.path != "" {
			if data, err := os.ReadFile(s.path + ".agents"); err == nil {
				var loaded agentRegistrySnapshot
				if err := json.Unmarshal(data, &loaded); err == nil {
					s.agentRegistry = loaded
				}
			}
		}
	}
	return cloneAgentRegistrySnapshot(s.agentRegistry)
}

func (s *settingsStore) saveAgentRegistrySnapshot(snapshot agentRegistrySnapshot) error {
	if s.path == "" {
		return errors.New("settings path is empty")
	}
	b, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path+".agents", b, 0o600); err != nil {
		return err
	}
	s.mu.Lock()
	s.agentRegistry = cloneAgentRegistrySnapshot(snapshot)
	s.agentRegistryLoaded = true
	s.mu.Unlock()
	return nil
}

func sanitizeAgentSlug(s string) string {
	slug := strings.Trim(agentSlugSeparator.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-"), "-")
	if len(slug) > 64 {
		slug = strings.TrimRight(slug[:64], "-")
	}
	return slug
}

func shortAgentHash(value string, n int) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(value))))
	encoded := hex.EncodeToString(sum[:])
	if n > 0 && n < len(encoded) {
		return encoded[:n]
	}
	return encoded
}

func stableAgentSlug(name, gptID string) string {
	if slug := sanitizeAgentSlug(name); slug != "" {
		return slug
	}
	if slug := sanitizeAgentSlug(gptID); slug != "" {
		return slug
	}
	return "agent-" + shortAgentHash(gptID, 8)
}

func assignUniqueSlug(base, gptID string, used map[string]string) string {
	if owner, taken := used[base]; !taken || strings.EqualFold(owner, gptID) {
		return base
	}
	for _, n := range []int{6, 8, 12} {
		suffix := shortAgentHash(gptID, n)
		prefix := base
		maxPrefix := 64 - 1 - len(suffix)
		if maxPrefix < 1 {
			prefix = "agent"
		} else if len(prefix) > maxPrefix {
			prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		}
		candidate := prefix + "-" + suffix
		if owner, taken := used[candidate]; !taken || strings.EqualFold(owner, gptID) {
			return candidate
		}
	}
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("%d", i)
		prefix := base
		maxPrefix := 64 - 1 - len(suffix)
		if len(prefix) > maxPrefix {
			prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		}
		candidate := prefix + "-" + suffix
		if owner, taken := used[candidate]; !taken || strings.EqualFold(owner, gptID) {
			return candidate
		}
	}
}

func isCallableAgentType(agentType string) bool {
	return agentType == "CustomEngineCopilot" || agentType == "DeclarativeCopilot"
}

func hasCapability(gptIdentifier map[string]any, name string) bool {
	if len(gptIdentifier) == 0 {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return false
	}
	var walk func(any) bool
	walk = func(value any) bool {
		switch node := value.(type) {
		case map[string]any:
			for key, child := range node {
				if strings.EqualFold(key, "capabilities") {
					switch caps := child.(type) {
					case []any:
						for _, elem := range caps {
							switch capItem := elem.(type) {
							case string:
								if strings.EqualFold(strings.TrimSpace(capItem), target) {
									return true
								}
							case map[string]any:
								if strings.EqualFold(selectorString(capItem, "name", "type", "id"), target) {
									return true
								}
							}
						}
					case []string:
						for _, capItem := range caps {
							if strings.EqualFold(strings.TrimSpace(capItem), target) {
								return true
							}
						}
					}
					continue
				}
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range node {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(gptIdentifier)
}

func agentWebSearchEnabled(agentType, gptID, compliantAgentName string, gptIdentifier map[string]any, manualEnable bool) bool {
	if manualEnable {
		return true
	}
	if agentType != "DeclarativeCopilot" {
		return false
	}
	if compliantAgentName == "ResearcherAgent" || strings.HasSuffix(strings.ToLower(gptID), ".dr_work") {
		return false
	}
	return compliantAgentName == "AnalystAgent" ||
		strings.HasSuffix(strings.ToLower(gptID), ".diceberry") ||
		hasCapability(gptIdentifier, "WebSearch")
}

func assignAgentSlugs(snapshot *agentRegistrySnapshot, enabled []auth.AccountToken, manual []manualAgentConfig) {
	if snapshot.Slugs == nil {
		snapshot.Slugs = make(map[string]string)
	}
	// Canonicalize pre-existing slug ownership deterministically by gptId.
	used := make(map[string]string, len(snapshot.Slugs))
	existingKeys := make([]string, 0, len(snapshot.Slugs))
	for gptID := range snapshot.Slugs {
		existingKeys = append(existingKeys, gptID)
	}
	slices.SortFunc(existingKeys, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	for _, gptID := range existingKeys {
		slug := sanitizeAgentSlug(snapshot.Slugs[gptID])
		if slug == "" {
			delete(snapshot.Slugs, gptID)
			continue
		}
		if owner, taken := used[slug]; taken && !strings.EqualFold(owner, gptID) {
			slug = assignUniqueSlug(slug, gptID, used)
		}
		snapshot.Slugs[gptID] = slug
		used[slug] = gptID
	}

	// Collect unique discovered agents from enabled accounts in deterministic order.
	discovered := make(map[string]discoveredAgent)
	for _, account := range enabled {
		for _, agent := range snapshot.Accounts[account.ID] {
			if isIgnoredAgentID(agent.GPTID) {
				continue
			}
			key := strings.ToLower(agent.GPTID)
			if existing, ok := discovered[key]; ok {
				mergeDiscoveredAgent(&existing, agent)
				discovered[key] = existing
			} else {
				discovered[key] = cloneDiscoveredAgent(agent)
			}
		}
	}
	discoveredKeys := make([]string, 0, len(discovered))
	for key := range discovered {
		discoveredKeys = append(discoveredKeys, key)
	}
	slices.Sort(discoveredKeys)
	for _, key := range discoveredKeys {
		agent := discovered[key]
		if existing := snapshot.Slugs[agent.GPTID]; existing != "" {
			continue
		}
		// Match case-insensitively in case snapshot key casing differed.
		found := false
		for id, slug := range snapshot.Slugs {
			if strings.EqualFold(id, agent.GPTID) && slug != "" {
				found = true
				break
			}
		}
		if found {
			continue
		}
		preferredName := firstNonEmptySetting(agent.DisplayName, agent.Name)
		base := stableAgentSlug(preferredName, agent.GPTID)
		slug := assignUniqueSlug(base, agent.GPTID, used)
		snapshot.Slugs[agent.GPTID] = slug
		used[slug] = agent.GPTID
	}

	for _, m := range normalizeManualAgents(manual) {
		if isIgnoredAgentID(m.GPTID) {
			continue
		}
		if m.Slug != "" {
			slug := assignUniqueSlug(m.Slug, m.GPTID, used)
			if existing := snapshot.Slugs[m.GPTID]; existing != "" && existing != slug {
				delete(used, existing)
			}
			snapshot.Slugs[m.GPTID] = slug
			used[slug] = m.GPTID
			continue
		}
		if snapshot.Slugs[m.GPTID] != "" {
			continue
		}
		base := stableAgentSlug(m.Name, m.GPTID)
		slug := assignUniqueSlug(base, m.GPTID, used)
		snapshot.Slugs[m.GPTID] = slug
		used[slug] = m.GPTID
	}
}

func mergeDiscoveredAgent(dst *discoveredAgent, src discoveredAgent) {
	if dst.Source == "" {
		dst.Source = src.Source
	}
	if dst.Version == "" {
		dst.Version = src.Version
	}
	if dst.Type == "" {
		dst.Type = src.Type
	}
	if dst.Name == "" {
		dst.Name = src.Name
	}
	if dst.DisplayName == "" {
		dst.DisplayName = src.DisplayName
	}
	if dst.Description == "" {
		dst.Description = src.Description
	}
	if dst.DeveloperName == "" {
		dst.DeveloperName = src.DeveloperName
	}
	dst.IsOwner = dst.IsOwner || src.IsOwner
	dst.IsPinned = dst.IsPinned || src.IsPinned
	dst.IsHidden = dst.IsHidden && src.IsHidden
	if dst.AcquisitionState == "" || (dst.AcquisitionState != "Acquired" && src.AcquisitionState == "Acquired") {
		dst.AcquisitionState = src.AcquisitionState
	}
	if dst.BuilderName == "" {
		dst.BuilderName = src.BuilderName
	}
	if dst.AppKind == "" {
		dst.AppKind = src.AppKind
	}
	if dst.SchemaName == "" {
		dst.SchemaName = src.SchemaName
	}
	if dst.Environment == "" {
		dst.Environment = src.Environment
	}
	if dst.CompliantAgentName == "" {
		dst.CompliantAgentName = src.CompliantAgentName
	}
	dst.IsStreamHubEligible = dst.IsStreamHubEligible || src.IsStreamHubEligible
	if len(dst.RequiredClientFeatures) == 0 && len(src.RequiredClientFeatures) > 0 {
		dst.RequiredClientFeatures = append([]string(nil), src.RequiredClientFeatures...)
	}
	if dst.GPTIdentifier == nil && src.GPTIdentifier != nil {
		dst.GPTIdentifier = cloneMapAny(src.GPTIdentifier)
	}
	if dst.Path == "" {
		dst.Path = src.Path
	}
	if src.LastUsedTime != "" && (dst.LastUsedTime == "" || src.LastUsedTime > dst.LastUsedTime) {
		dst.LastUsedTime = src.LastUsedTime
	}
}

func (s *settingsStore) applyDiscoveredAgents(accounts []auth.AccountToken, fetched map[string][]discoveredAgent, failedCount int) (agentSyncResult, error) {
	s.agentSyncMu.Lock()
	defer s.agentSyncMu.Unlock()

	next := s.agentRegistrySnapshot()
	if next.Accounts == nil {
		next.Accounts = make(map[string][]discoveredAgent)
	}
	if next.Slugs == nil {
		next.Slugs = make(map[string]string)
	}
	enabled := make([]auth.AccountToken, 0, len(accounts))
	for _, account := range accounts {
		if !account.ScheduleDisabled {
			enabled = append(enabled, account)
		}
	}
	result := agentSyncResult{FailedAccounts: failedCount}
	for accountID, agents := range fetched {
		copied := make([]discoveredAgent, len(agents))
		for i, a := range agents {
			copied[i] = cloneDiscoveredAgent(a)
		}
		next.Accounts[accountID] = copied
		result.SyncedAccounts++
	}
	next.UpdatedAt = time.Now().UTC()
	cfg := s.get()
	assignAgentSlugs(&next, enabled, cfg.ManualAgents)
	if err := s.saveAgentRegistrySnapshot(next); err != nil {
		return result, fmt.Errorf("persist agent registry snapshot: %w", err)
	}
	unique := make(map[string]string)
	for _, account := range enabled {
		for _, a := range next.Accounts[account.ID] {
			key := strings.ToLower(a.GPTID)
			if _, exists := unique[key]; !exists {
				unique[key] = a.Type
			}
		}
	}
	result.DiscoveredAgents = len(unique)
	for _, t := range unique {
		if isCallableAgentType(t) {
			result.CallableAgents++
		}
	}
	return result, nil
}

func (s *Server) syncAgents(ctx context.Context) (agentSyncResult, error) {
	if s == nil || s.tokens == nil || s.settings == nil {
		return agentSyncResult{}, errors.New("agent sync is not initialized")
	}
	if !s.settings.get().agentDiscoveryEnabled() {
		return agentSyncResult{}, nil
	}
	accounts := s.tokens.List()
	fetched := make(map[string][]discoveredAgent)
	failed := 0
	var firstErr error
	for _, account := range accounts {
		if account.ScheduleDisabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return agentSyncResult{}, err
		}
		if account.RefreshToken == "" || account.TID == "" {
			failed++
			if firstErr == nil {
				firstErr = errors.New("account needs Microsoft 365 authorization")
			}
			continue
		}
		clientID := strings.TrimSpace(account.ClientID)
		if clientID == "" {
			clientID = strings.TrimSpace(os.Getenv("M365_CLIENT_ID"))
		}
		if clientID == "" {
			clientID = auth.DefaultClientID
		}
		client := NewM365CloudClientWithRefresh(clientID, account.TID, account.RefreshToken, func(oldToken, newToken string) error {
			return s.tokens.UpdateRefreshToken(account.ID, newToken, oldToken)
		})
		fetchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		snapshot, err := client.fetchNavPaneSnapshotContext(fetchCtx)
		cancel()
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		fetched[account.ID] = snapshot.Agents
	}
	if len(fetched) == 0 {
		if failed == 0 {
			return agentSyncResult{}, errors.New("no enabled accounts available for agent sync")
		}
		return agentSyncResult{FailedAccounts: failed}, fmt.Errorf("agent sync failed for all enabled accounts: %w", firstErr)
	}
	result, err := s.settings.applyDiscoveredAgents(accounts, fetched, failed)
	if err != nil {
		return result, err
	}
	log.Printf("[agent-sync] synced_accounts=%d failed_accounts=%d discovered_agents=%d callable_agents=%d",
		result.SyncedAccounts, result.FailedAccounts, result.DiscoveredAgents, result.CallableAgents)
	return result, nil
}

func agentMatchesPolicyEntry(agent resolvedAgent, entry string) bool {
	q := strings.ToLower(strings.TrimSpace(entry))
	if q == "" {
		return false
	}
	return q == strings.ToLower(agent.Slug) ||
		q == strings.ToLower(agent.ModelID) ||
		q == strings.ToLower(agent.GPTID) ||
		q == strings.ToLower(agent.DisplayName) ||
		q == strings.ToLower(agent.Name)
}

func agentMatchesAny(agent resolvedAgent, entries []string) bool {
	for _, entry := range entries {
		if agentMatchesPolicyEntry(agent, entry) {
			return true
		}
	}
	return false
}

func buildResolvedAgent(d discoveredAgent, slug string, accountIDs []string, manual bool, manualWebSearch, manualPinned bool, pinnedList []string) resolvedAgent {
	displayName := firstNonEmptySetting(d.DisplayName, d.Name, d.GPTID)
	name := firstNonEmptySetting(d.Name, d.DisplayName, d.GPTID)
	source := firstNonEmptySetting(d.Source, "MOS3")
	agent := resolvedAgent{
		GPTID:                  d.GPTID,
		Source:                 source,
		Version:                d.Version,
		Type:                   d.Type,
		Name:                   name,
		DisplayName:            displayName,
		Slug:                   slug,
		MCPToolName:            "ask_" + strings.ReplaceAll(slug, "-", "_"),
		ModelID:                "agent/" + slug,
		Description:            d.Description,
		DeveloperName:          d.DeveloperName,
		IsOwner:                d.IsOwner,
		AcquisitionState:       d.AcquisitionState,
		SchemaName:             d.SchemaName,
		Environment:            d.Environment,
		BuilderName:            d.BuilderName,
		CompliantAgentName:     d.CompliantAgentName,
		IsStreamHubEligible:    d.IsStreamHubEligible,
		RequiredClientFeatures: append([]string(nil), d.RequiredClientFeatures...),
		GPTIdentifier:          cloneMapAny(d.GPTIdentifier),
		EnableWebSearch:        agentWebSearchEnabled(d.Type, d.GPTID, d.CompliantAgentName, d.GPTIdentifier, manualWebSearch),
		Callable:               isCallableAgentType(d.Type),
		Manual:                 manual,
		AccountIDs:             accountIDs,
		LastUsedTime:           d.LastUsedTime,
	}
	agent.Pinned = d.IsPinned || manualPinned || agentMatchesAny(agent, pinnedList)
	return agent
}

func (s *Server) listResolvedAgents(includePlugins bool) []resolvedAgent {
	if s == nil || s.settings == nil {
		return nil
	}
	cfg := s.settings.get()
	snapshot := s.settings.agentRegistrySnapshot()

	type candidate struct {
		agent           discoveredAgent
		accountIDs      []string
		manual          bool
		manualSlug      string
		manualWebSearch bool
		manualPinned    bool
	}
	byID := make(map[string]*candidate)

	if cfg.agentDiscoveryEnabled() {
		var accountIDs []string
		if s.tokens != nil {
			for _, account := range s.tokens.List() {
				if !account.ScheduleDisabled {
					accountIDs = append(accountIDs, account.ID)
				}
			}
		} else {
			for id := range snapshot.Accounts {
				accountIDs = append(accountIDs, id)
			}
			slices.Sort(accountIDs)
		}
		for _, accountID := range accountIDs {
			for _, d := range snapshot.Accounts[accountID] {
				if isIgnoredAgentID(d.GPTID) {
					continue
				}
				key := strings.ToLower(d.GPTID)
				c, exists := byID[key]
				if !exists {
					copied := cloneDiscoveredAgent(d)
					byID[key] = &candidate{agent: copied, accountIDs: []string{accountID}}
					continue
				}
				mergeDiscoveredAgent(&c.agent, d)
				if !slices.Contains(c.accountIDs, accountID) {
					c.accountIDs = append(c.accountIDs, accountID)
				}
			}
		}
	}

	for _, m := range normalizeManualAgents(cfg.ManualAgents) {
		if isIgnoredAgentID(m.GPTID) {
			continue
		}
		key := strings.ToLower(m.GPTID)
		c, exists := byID[key]
		if !exists {
			c = &candidate{
				agent: discoveredAgent{
					GPTID:       m.GPTID,
					Source:      m.Source,
					Version:     m.Version,
					Type:        m.Type,
					Name:        m.Name,
					DisplayName: m.Name,
					Description: m.Description,
				},
			}
			byID[key] = c
		} else {
			if m.Source != "" && c.agent.Source == "" {
				c.agent.Source = m.Source
			}
			if m.Version != "" {
				c.agent.Version = m.Version
			}
			if m.Type != "" {
				c.agent.Type = m.Type
			}
			if m.Name != "" {
				c.agent.Name = m.Name
				c.agent.DisplayName = m.Name
			}
			if m.Description != "" {
				c.agent.Description = m.Description
			}
		}
		c.manual = true
		c.manualSlug = m.Slug
		c.manualWebSearch = c.manualWebSearch || m.EnableWebSearch
		c.manualPinned = c.manualPinned || m.Pinned
	}

	// Build slug lookup with persisted slugs first for stability.
	persistedByLower := make(map[string]string, len(snapshot.Slugs))
	usedSlugs := make(map[string]string, len(snapshot.Slugs))
	slugKeys := make([]string, 0, len(snapshot.Slugs))
	for gptID := range snapshot.Slugs {
		slugKeys = append(slugKeys, gptID)
	}
	slices.SortFunc(slugKeys, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	for _, gptID := range slugKeys {
		slug := sanitizeAgentSlug(snapshot.Slugs[gptID])
		if slug == "" {
			continue
		}
		if owner, taken := usedSlugs[slug]; taken && !strings.EqualFold(owner, gptID) {
			slug = assignUniqueSlug(slug, gptID, usedSlugs)
		}
		persistedByLower[strings.ToLower(gptID)] = slug
		usedSlugs[slug] = gptID
	}

	keys := make([]string, 0, len(byID))
	for key := range byID {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	resolved := make([]resolvedAgent, 0, len(keys))
	for _, key := range keys {
		c := byID[key]
		slices.Sort(c.accountIDs)
		slug := persistedByLower[key]
		if c.manual && c.manualSlug != "" {
			if prev := slug; prev != "" && prev != c.manualSlug && strings.EqualFold(usedSlugs[prev], c.agent.GPTID) {
				delete(usedSlugs, prev)
			}
			slug = assignUniqueSlug(c.manualSlug, c.agent.GPTID, usedSlugs)
			usedSlugs[slug] = c.agent.GPTID
		} else if slug == "" {
			base := stableAgentSlug(firstNonEmptySetting(c.agent.DisplayName, c.agent.Name), c.agent.GPTID)
			slug = assignUniqueSlug(base, c.agent.GPTID, usedSlugs)
			usedSlugs[slug] = c.agent.GPTID
		}

		agent := buildResolvedAgent(c.agent, slug, c.accountIDs, c.manual, c.manualWebSearch, c.manualPinned, cfg.PinnedAgents)
		if !includePlugins && !agent.Callable {
			continue
		}
		if agentMatchesAny(agent, cfg.AgentDenylist) {
			continue
		}
		if len(cfg.AgentAllowlist) > 0 && !agent.Manual && !agentMatchesAny(agent, cfg.AgentAllowlist) {
			continue
		}
		resolved = append(resolved, agent)
	}

	slices.SortFunc(resolved, func(a, b resolvedAgent) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		if a.IsOwner != b.IsOwner {
			if a.IsOwner {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(a.DisplayName), strings.ToLower(b.DisplayName)); c != 0 {
			return c
		}
		if c := strings.Compare(strings.ToLower(a.Slug), strings.ToLower(b.Slug)); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.GPTID), strings.ToLower(b.GPTID))
	})
	return resolved
}

func (s *Server) resolveAgent(identifier string) (resolvedAgent, bool) {
	q := strings.ToLower(strings.TrimSpace(identifier))
	if q == "" {
		return resolvedAgent{}, false
	}
	agents := s.listResolvedAgents(false)
	for _, a := range agents {
		if strings.ToLower(a.GPTID) == q {
			return a, true
		}
	}
	for _, a := range agents {
		if strings.ToLower(a.Slug) == q || strings.ToLower(a.ModelID) == q || strings.ToLower(a.MCPToolName) == q {
			return a, true
		}
	}
	for _, a := range agents {
		if strings.ToLower(a.DisplayName) == q || strings.ToLower(a.Name) == q {
			return a, true
		}
	}
	return resolvedAgent{}, false
}

func (s *Server) promotedMCPAgents() []resolvedAgent {
	if s == nil || s.settings == nil {
		return nil
	}
	cfg := s.settings.get()
	callable := s.listResolvedAgents(false)
	if len(callable) == 0 {
		return nil
	}
	if len(cfg.PinnedAgents) > 0 {
		seen := make(map[string]struct{})
		out := make([]resolvedAgent, 0, len(cfg.PinnedAgents))
		for _, entry := range cfg.PinnedAgents {
			if strings.TrimSpace(entry) == "" {
				continue
			}
			for _, a := range callable {
				if !agentMatchesPolicyEntry(a, entry) {
					continue
				}
				key := strings.ToLower(a.GPTID)
				if _, exists := seen[key]; exists {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, a)
			}
		}
		return out
	}
	limit := cfg.effectiveAgentMCPDedicatedLimit()
	if limit <= 0 {
		return nil
	}
	if limit > len(callable) {
		limit = len(callable)
	}
	return callable[:limit]
}
