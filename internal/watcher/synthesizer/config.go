package synthesizer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/diff"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
)

// ConfigSynthesizer generates Auth entries from configuration API keys.
// It handles Gemini, Interactions, Claude, Codex, xAI, OpenAI-compat, and Vertex-compat providers.
type ConfigSynthesizer struct{}

// NewConfigSynthesizer creates a new ConfigSynthesizer instance.
func NewConfigSynthesizer() *ConfigSynthesizer {
	return &ConfigSynthesizer{}
}

// addProviderPriority preserves the supplier tier independently of per-key overrides.
func addProviderPriority(attrs map[string]string, group string, priority int) {
	attrs[coreauth.AttributeProviderGroup] = group
	attrs[coreauth.AttributeProviderPriority] = strconv.Itoa(priority)
}

// authProxyConnectionPool converts a per-credential pool override from config into
// the SDK representation carried on the auth record. Values are copied so the auth
// snapshot never aliases a live config field.
func authProxyConnectionPool(pool *config.ProxyConnectionPoolConfig) *coreauth.ProxyConnectionPoolOverride {
	return credentials.ConnectionPoolOverride(pool)
}

// openAICompatConnectionPool resolves the pool override for one OpenAI-compatible
// key: the per-key block wins field by field, so a key that overrides only one value
// keeps inheriting the provider-group default for the rest.
// OpenAICompatConnectionPool resolves the effective connection-pool config for an OpenAI-compatible entry.
func OpenAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	return openAICompatConnectionPool(compat, entry)
}

func openAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	var group *config.ProxyConnectionPoolConfig
	if compat != nil {
		group = compat.ConnectionPool
	}
	if entry == nil || entry.ConnectionPool == nil {
		return group
	}
	merged := *entry.ConnectionPool
	if group != nil {
		if merged.Enabled == nil {
			merged.Enabled = group.Enabled
		}
		if strings.TrimSpace(merged.IdleConnTimeout) == "" {
			merged.IdleConnTimeout = group.IdleConnTimeout
		}
		if merged.MaxIdleConnsPerHost == nil {
			merged.MaxIdleConnsPerHost = group.MaxIdleConnsPerHost
		}
	}
	return &merged
}

// ConfigCredential retains the exact source position even when an earlier
// entry was filtered. KeyIndex is -1 unless a nested compatibility key was used.
type ConfigCredential struct {
	Auth     *coreauth.Auth
	Family   string
	Index    int
	KeyIndex int
}

// Synthesize generates Auth entries from config API keys.
func (s *ConfigSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	rows, err := s.ConfigCredentials(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*coreauth.Auth, len(rows))
	for i := range rows {
		out[i] = rows[i].Auth
	}
	return out, nil
}

// ConfigCredentials returns the generated auths and their configuration origins.
func (s *ConfigSynthesizer) ConfigCredentials(ctx *SynthesisContext) ([]ConfigCredential, error) {
	out := make([]ConfigCredential, 0, 32)
	if ctx == nil || ctx.Config == nil {
		return out, nil
	}
	if ctx.IDGenerator == nil {
		local := *ctx
		local.IDGenerator = NewStableIDGenerator()
		ctx = &local
	}
	if errValidate := ctx.Config.ValidateCredentialWeights(); errValidate != nil {
		return nil, fmt.Errorf("synthesize config API key auths: %w", errValidate)
	}

	// Gemini API Keys
	out = append(out, s.synthesizeGeminiKeys(ctx)...)
	// Native Interactions API Keys
	out = append(out, s.synthesizeInteractionsKeys(ctx)...)
	// Claude API Keys
	out = append(out, s.synthesizeClaudeKeys(ctx)...)
	// Codex API Keys
	out = append(out, s.synthesizeCodexKeys(ctx)...)
	// xAI API Keys
	out = append(out, s.synthesizeXAIKeys(ctx)...)
	// Meta API Keys
	out = append(out, s.synthesizeMetaKeys(ctx)...)
	// OpenAI-compat
	out = append(out, s.synthesizeOpenAICompat(ctx)...)
	// Media providers
	out = append(out, s.synthesizeMediaProviders(ctx)...)
	// Vertex-compat
	out = append(out, s.synthesizeVertexCompat(ctx)...)

	return out, nil
}

// synthesizeGeminiKeys creates Auth entries for Gemini API keys.
func (s *ConfigSynthesizer) synthesizeGeminiKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.GeminiKey, "gemini:apikey", "gemini", "gemini-apikey", constant.Gemini)
}

// synthesizeInteractionsKeys creates Auth entries for native Interactions API keys.
func (s *ConfigSynthesizer) synthesizeInteractionsKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.InteractionsKey, "gemini-interactions:apikey", "interactions", "interactions-apikey", constant.GeminiInteractions)
}

func (s *ConfigSynthesizer) synthesizeGeminiKeyEntries(ctx *SynthesisContext, entries []config.GeminiKey, idKind, sourceName, label, provider string) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		base := strings.TrimSpace(entry.BaseURL)
		prefix := strings.TrimSpace(entry.Prefix)
		displayLabel := strings.TrimSpace(entry.Name)
		if displayLabel == "" {
			displayLabel = label
		}
		effectiveKeys := config.EffectiveNativeAPIKeys(entry.APIKey, entry.Priority, entry.ProxyURL, entry.APIKeyEntries, entry.BaseURL)
		for _, effective := range effectiveKeys {
			resolvedBase := effective.BaseURL
			if resolvedBase == "" {
				resolvedBase = base
			}
			id, token := nextNativeAuthID(idGen, idKind, effective, resolvedBase)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", sourceName, token),
				"config_index": strconv.Itoa(i),
			}
			if effective.APIKey != "" {
				attrs["api_key"] = effective.APIKey
			}
			if entry.Name != "" {
				attrs["provider_name"] = strings.TrimSpace(entry.Name)
			}
			metadata := map[string]any{}
			if entry.DisableCooling != nil {
				metadata["disable_cooling"] = *entry.DisableCooling
			}
			addRequestRetryToMetadata(entry.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
			if effective.Priority != 0 || (effective.Index >= 0 && entry.APIKeyEntries[effective.Index].Priority != nil) {
				attrs["priority"] = strconv.Itoa(effective.Priority)
			}
			addProviderPriority(attrs, fmt.Sprintf("%s:%d", provider, i), entry.Priority)
			credentials.ApplyAccountID(entry.AccountID, attrs)
			credentials.ApplyWeight(entry.Weight, attrs)
			if resolvedBase != "" {
				attrs["base_url"] = resolvedBase
			}
			credentials.ApplyGeminiOptions(entry, attrs)
			if hash := diff.ComputeGeminiModelsHash(entry.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(entry.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            provider,
				Label:               displayLabel,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				ProxyURL:            effective.ProxyURL,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
			}
			ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
		}
	}
	return out
}

// synthesizeClaudeKeys creates Auth entries for Claude API keys.
func (s *ConfigSynthesizer) synthesizeClaudeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.ClaudeKey))
	for i := range cfg.ClaudeKey {
		ck := cfg.ClaudeKey[i]
		base := strings.TrimSpace(ck.BaseURL)
		prefix := strings.TrimSpace(ck.Prefix)
		displayLabel := strings.TrimSpace(ck.Name)
		if displayLabel == "" {
			displayLabel = "claude-apikey"
		}
		effectiveKeys := config.EffectiveNativeAPIKeys(ck.APIKey, ck.Priority, ck.ProxyURL, ck.APIKeyEntries, ck.BaseURL)
		for _, effective := range effectiveKeys {
			resolvedBase := effective.BaseURL
			if resolvedBase == "" {
				resolvedBase = base
			}
			id, token := nextNativeAuthID(idGen, "claude:apikey", effective, resolvedBase)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:claude[%s]", token),
				"config_index": strconv.Itoa(i),
			}
			if effective.APIKey != "" {
				attrs["api_key"] = effective.APIKey
			}
			if ck.Name != "" {
				attrs["provider_name"] = strings.TrimSpace(ck.Name)
			}
			metadata := map[string]any{}
			if ck.DisableCooling != nil {
				metadata["disable_cooling"] = *ck.DisableCooling
			}
			addRequestRetryToMetadata(ck.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(ck.RequestScopedErrors, metadata)
			if effective.Priority != 0 || (effective.Index >= 0 && ck.APIKeyEntries[effective.Index].Priority != nil) {
				attrs["priority"] = strconv.Itoa(effective.Priority)
			}
			addProviderPriority(attrs, fmt.Sprintf("claude:%d", i), ck.Priority)
			credentials.ApplyAccountID(ck.AccountID, attrs)
			credentials.ApplyWeight(ck.Weight, attrs)
			if resolvedBase != "" {
				attrs["base_url"] = resolvedBase
			}
			credentials.ApplyClaudeAttributes(ck, attrs)
			if hash := diff.ComputeClaudeModelsHash(ck.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(ck.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            "claude",
				Label:               displayLabel,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				ProxyURL:            effective.ProxyURL,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(ck.ConnectionPool),
			}
			ApplyAuthExcludedModelsMeta(a, ck.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
		}
	}
	return out
}

// synthesizeCodexKeys creates Auth entries for Codex API keys.
func (s *ConfigSynthesizer) synthesizeCodexKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.CodexKey, "codex")
}

// synthesizeXAIKeys creates Auth entries for xAI API keys.
func (s *ConfigSynthesizer) synthesizeXAIKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.XAIKey, "xai")
}

// synthesizeMetaKeys creates Auth entries for Meta API keys.
func (s *ConfigSynthesizer) synthesizeMetaKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.MetaKey, "meta")
}

func (s *ConfigSynthesizer) synthesizeCodexStyleKeys(ctx *SynthesisContext, entries []config.CodexKey, provider string) []ConfigCredential {
	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		effectiveKeys := config.EffectiveNativeAPIKeys(entry.APIKey, entry.Priority, entry.ProxyURL, entry.APIKeyEntries, entry.BaseURL)
		for _, effective := range effectiveKeys {
			a := synthesizeCodexStyleKey(ctx, entry, effective, i, provider)
			if a == nil {
				continue
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
		}
	}
	return out
}

// SynthesizeCodexAuth uses production credential attributes for a single selected key.
// Callers may use an empty key only with an explicit header credential.
func SynthesizeCodexAuth(ctx *SynthesisContext, entry config.CodexKey, effective config.EffectiveNativeAPIKey, index int) *coreauth.Auth {
	return synthesizeCodexStyleKey(ctx, entry, effective, index, "codex")
}

func synthesizeCodexStyleKey(ctx *SynthesisContext, entry config.CodexKey, effective config.EffectiveNativeAPIKey, index int, provider string) *coreauth.Auth {
	now, idGen := ctx.Now, ctx.IDGenerator
	prefix := strings.TrimSpace(entry.Prefix)
	baseURL := strings.TrimSpace(entry.BaseURL)
	resolvedBaseURL := effective.BaseURL
	if resolvedBaseURL == "" {
		resolvedBaseURL = baseURL
	}
	label := strings.TrimSpace(entry.Name)
	if label == "" {
		label = provider + "-apikey"
	}
	id, token := nextNativeAuthID(idGen, provider+":apikey", effective, resolvedBaseURL)
	attrs := map[string]string{
		"source":       fmt.Sprintf("config:%s[%s]", provider, token),
		"config_index": strconv.Itoa(index),
	}
	if effective.APIKey == "" {
		attrs[coreauth.AttributeAuthKind] = coreauth.AuthKindAPIKey
	}
	if effective.APIKey != "" {
		attrs["api_key"] = effective.APIKey
	}
	if entry.Name != "" {
		attrs["provider_name"] = strings.TrimSpace(entry.Name)
	}
	metadata := map[string]any{}
	if entry.DisableCooling != nil {
		metadata["disable_cooling"] = *entry.DisableCooling
	}
	addRequestRetryToMetadata(entry.RequestRetry, metadata)
	addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
	if effective.Priority != 0 || (effective.Index >= 0 && entry.APIKeyEntries[effective.Index].Priority != nil) {
		attrs["priority"] = strconv.Itoa(effective.Priority)
	}
	addProviderPriority(attrs, fmt.Sprintf("%s:%d", provider, index), entry.Priority)
	credentials.ApplyAccountID(entry.AccountID, attrs)
	credentials.ApplyWeight(entry.Weight, attrs)
	if resolvedBaseURL != "" {
		attrs["base_url"] = resolvedBaseURL
	}
	credentials.ApplyCodexOptions(provider, entry, attrs)
	if provider == "codex" && entry.ResponsesFirstOutputTimeoutSeconds > 0 {
		attrs[coreauth.AttributeResponsesFirstOutputTimeoutSeconds] = strconv.Itoa(entry.ResponsesFirstOutputTimeoutSeconds)
	}
	if hash := diff.ComputeCodexModelsHash(entry.Models); hash != "" {
		attrs["models_hash"] = hash
	}
	addConfigHeadersToAttrs(entry.Headers, attrs)
	a := &coreauth.Auth{
		ID: id, Provider: provider, Label: label, Prefix: prefix, Status: coreauth.StatusActive,
		ProxyURL: effective.ProxyURL, Attributes: attrs, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
		ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
	}
	ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
	if len(a.Metadata) == 0 {
		a.Metadata = nil
	}
	return a
}

type nativeIDGenerator interface {
	Next(kind string, parts ...string) (string, string)
}

func nextNativeAuthID(idGen nativeIDGenerator, kind string, key config.EffectiveNativeAPIKey, baseURL string) (string, string) {
	if stableID := strings.TrimSpace(key.AuthID); stableID != "" && strings.HasPrefix(stableID, kind+":") {
		token := strings.TrimPrefix(stableID, kind+":")
		if strings.TrimSpace(token) == "" {
			_, token = idGen.Next(kind, stableID)
		}
		return stableID, token
	}
	if key.Index < 0 {
		return idGen.Next(kind, key.APIKey, baseURL)
	}
	return idGen.Next(kind, key.APIKey, baseURL, strconv.Itoa(key.Index))
}

// synthesizeOpenAICompat creates Auth entries for OpenAI-compatible providers.
func (s *ConfigSynthesizer) synthesizeOpenAICompat(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0)
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		prefix := strings.TrimSpace(compat.Prefix)
		providerName := strings.ToLower(strings.TrimSpace(compat.Name))
		if providerName == "" {
			providerName = "openai-compatibility"
		}
		internalProviderKey := util.OpenAICompatibleProviderKey(providerName)
		base := strings.TrimSpace(compat.BaseURL)
		disableCooling := compat.DisableCooling

		// Handle new APIKeyEntries format (preferred)
		createdEntries := 0
		for j := range compat.APIKeyEntries {
			entry := &compat.APIKeyEntries[j]
			key := strings.TrimSpace(entry.APIKey)
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			effectivePool := openAICompatConnectionPool(compat, entry)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{key, base, proxyURL}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			accountID := strings.TrimSpace(entry.AccountID)
			if accountID == "" {
				accountID = strings.TrimSpace(compat.AccountID)
			}
			credentials.ApplyAccountID(accountID, attrs)
			addProviderPriority(attrs, fmt.Sprintf("openai-compatibility:%d", i), compat.Priority)
			credentials.ApplyWeight(entry.Weight, attrs)
			if key != "" {
				attrs["api_key"] = key
			}
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				ProxyURL:            proxyURL,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, entry)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: "openai-compatibility", Index: i, KeyIndex: j})
			createdEntries++
		}
		// Fallback: create entry without API key if no APIKeyEntries
		if createdEntries == 0 {
			effectivePool := openAICompatConnectionPool(compat, nil)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{base}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			credentials.ApplyAccountID(compat.AccountID, attrs)
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, nil)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: "openai-compatibility", Index: i, KeyIndex: -1})
		}
	}
	return out
}

// synthesizeMediaProviders creates one runtime auth per media credential slot.
func (s *ConfigSynthesizer) synthesizeMediaProviders(ctx *SynthesisContext) []ConfigCredential {
	now := ctx.Now
	providers := MaterializeMediaProviderAuthIDs(ctx.Config.MediaProviders)
	out := make([]ConfigCredential, 0)
	for i := range providers {
		provider := &providers[i]
		if provider.Disabled {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(provider.Kind))
		name := strings.TrimSpace(provider.Name)
		base := strings.TrimSpace(provider.BaseURL)
		providerKey := util.MediaProviderKey(kind, name)
		fromEntries := len(provider.APIKeyEntries) > 0
		entries := provider.APIKeyEntries
		if len(entries) == 0 {
			entries = []config.MediaAPIKeyEntry{{AuthID: provider.AuthID}}
		}
		for j := range entries {
			entry := entries[j]
			key := strings.TrimSpace(entry.APIKey)
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			id := strings.TrimSpace(entry.AuthID)
			token := mediaProviderAuthSourceToken(id)
			attrs := map[string]string{
				"auth_kind":           "api_key",
				"source":              fmt.Sprintf("config:media-%s[%s]", kind, token),
				"base_url":            base,
				"media_kind":          kind,
				"media_provider_name": name,
				"provider_name":       name,
				"provider_key":        providerKey,
			}
			if key != "" {
				attrs["api_key"] = key
			}
			if header := strings.TrimSpace(provider.APIKeyHeader); header != "" {
				attrs["api_key_header"] = header
			}
			if prefix := strings.TrimSpace(provider.APIKeyPrefix); prefix != "" {
				attrs["api_key_prefix"] = prefix
			}
			priority := provider.Priority
			if entry.Priority != nil {
				priority = *entry.Priority
			}
			if priority != 0 || entry.Priority != nil || provider.Priority != 0 {
				attrs["priority"] = strconv.Itoa(priority)
			}
			addProviderPriority(attrs, fmt.Sprintf("media:%d", i), provider.Priority)
			credentials.ApplyWeight(entry.Weight, attrs)
			addConfigHeadersToAttrs(provider.Headers, attrs)
			metadata := map[string]any{}
			if provider.DisableCooling {
				metadata["disable_cooling"] = true
			}
			auth := &coreauth.Auth{
				ID: id, Provider: providerKey, Label: name, Prefix: strings.TrimSpace(provider.Prefix),
				Status: coreauth.StatusActive, ProxyURL: proxyURL, Attributes: attrs, Metadata: metadata,
				CreatedAt: now, UpdatedAt: now,
			}
			if len(auth.Metadata) == 0 {
				auth.Metadata = nil
			}
			keyIndex := -1
			if fromEntries {
				keyIndex = j
			}
			out = append(out, ConfigCredential{Auth: auth, Family: auth.Provider, Index: i, KeyIndex: keyIndex})
		}
	}
	return out
}

func MaterializeMediaProviderAuthIDs(providers []config.MediaProvider) []config.MediaProvider {
	out := make([]config.MediaProvider, len(providers))
	idGen := NewStableIDGenerator()
	used := make(map[string]struct{})
	reserve := func(preferred, generated string) string {
		candidate := strings.TrimSpace(preferred)
		if candidate == "" {
			candidate = generated
		}
		if _, exists := used[candidate]; exists {
			candidate = generated
			for suffix := 1; ; suffix++ {
				if _, exists := used[candidate]; !exists {
					break
				}
				candidate = fmt.Sprintf("%s-%d", generated, suffix)
			}
		}
		used[candidate] = struct{}{}
		return candidate
	}

	for i := range providers {
		provider := providers[i]
		provider.APIKeyEntries = append([]config.MediaAPIKeyEntry(nil), provider.APIKeyEntries...)
		kind := strings.ToLower(strings.TrimSpace(provider.Kind))
		name := strings.TrimSpace(provider.Name)
		base := strings.TrimSpace(provider.BaseURL)
		idKind := fmt.Sprintf("media-provider:%s:%s", kind, strings.ToLower(name))
		if len(provider.APIKeyEntries) == 0 {
			generated, _ := idGen.Next(idKind, "", base, "")
			provider.AuthID = reserve(provider.AuthID, generated)
		} else {
			for j := range provider.APIKeyEntries {
				entry := provider.APIKeyEntries[j]
				generated, _ := idGen.Next(idKind, entry.APIKey, base, entry.ProxyURL)
				entry.AuthID = reserve(entry.AuthID, generated)
				provider.APIKeyEntries[j] = entry
			}
		}
		out[i] = provider
	}
	return out
}

func mediaProviderAuthSourceToken(authID string) string {
	authID = strings.TrimSpace(authID)
	if separator := strings.LastIndexByte(authID, ':'); separator >= 0 && separator+1 < len(authID) {
		return authID[separator+1:]
	}
	return authID
}

// synthesizeVertexCompat creates Auth entries for Vertex-compatible providers.
func (s *ConfigSynthesizer) synthesizeVertexCompat(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.VertexCompatAPIKey))
	for i := range cfg.VertexCompatAPIKey {
		compat := &cfg.VertexCompatAPIKey[i]
		providerName := "vertex"
		base := strings.TrimSpace(compat.BaseURL)

		key := strings.TrimSpace(compat.APIKey)
		prefix := strings.TrimSpace(compat.Prefix)
		proxyURL := strings.TrimSpace(compat.ProxyURL)
		idKind := "vertex:apikey"
		idParts := []string{key, base, proxyURL}
		if poolID := config.FormatConnectionPoolDedupID(compat.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:vertex-apikey[%s]", token),
			"base_url":     base,
			"provider_key": providerName,
			"config_index": strconv.Itoa(i),
		}
		if compat.Priority != 0 {
			attrs["priority"] = strconv.Itoa(compat.Priority)
		}
		credentials.ApplyAccountID(compat.AccountID, attrs)
		credentials.ApplyWeight(compat.Weight, attrs)
		if key != "" {
			attrs["api_key"] = key
		}
		if hash := diff.ComputeVertexCompatModelsHash(compat.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		credentials.ApplyVertexAttributes(*compat, attrs)
		addConfigHeadersToAttrs(compat.Headers, attrs)
		metadata := map[string]any{}
		if compat.DisableCooling != nil {
			metadata["disable_cooling"] = *compat.DisableCooling
		}
		addRequestRetryToMetadata(compat.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   providerName,
			Label:      "vertex-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(compat.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, compat.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}
