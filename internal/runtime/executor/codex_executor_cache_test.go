package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexExecutorCacheHelper_OpenAIChatCompletions_StablePromptCacheKeyFromAPIKey(t *testing.T) {
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Set("userApiKey", "test-api-key")

	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	executor := &CodexExecutor{}
	rawJSON := []byte(`{"model":"gpt-5.3-codex","stream":true}`)
	req := cliproxyexecutor.Request{
		Model:   "gpt-5.3-codex",
		Payload: []byte(`{"model":"gpt-5.3-codex"}`),
	}
	url := "https://example.com/responses"

	httpReq, _, err := executor.cacheHelper(ctx, sdktranslator.FromString("openai"), url, req, rawJSON, nil)
	if err != nil {
		t.Fatalf("cacheHelper error: %v", err)
	}

	body, errRead := io.ReadAll(httpReq.Body)
	if errRead != nil {
		t.Fatalf("read request body: %v", errRead)
	}

	expectedKey := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:test-api-key")).String()
	gotKey := ojson.GetBytes(body, "prompt_cache_key").String()
	if gotKey != expectedKey {
		t.Fatalf("prompt_cache_key = %q, want %q", gotKey, expectedKey)
	}
	if gotConversation := httpReq.Header.Get("Conversation_id"); gotConversation != "" {
		t.Fatalf("Conversation_id = %q, want empty", gotConversation)
	}
	if gotSession := httpReq.Header["Session-Id"]; len(gotSession) != 1 || gotSession[0] != expectedKey {
		t.Fatalf("Session-Id = %#v, want [%q]", gotSession, expectedKey)
	}
	if gotLegacySession := httpReq.Header.Get("Session_id"); gotLegacySession != "" {
		t.Fatalf("Session_id = %q, want empty", gotLegacySession)
	}

	httpReq2, _, err := executor.cacheHelper(ctx, sdktranslator.FromString("openai"), url, req, rawJSON, nil)
	if err != nil {
		t.Fatalf("cacheHelper error (second call): %v", err)
	}
	body2, errRead2 := io.ReadAll(httpReq2.Body)
	if errRead2 != nil {
		t.Fatalf("read request body (second call): %v", errRead2)
	}
	gotKey2 := ojson.GetBytes(body2, "prompt_cache_key").String()
	if gotKey2 != expectedKey {
		t.Fatalf("prompt_cache_key (second call) = %q, want %q", gotKey2, expectedKey)
	}
}

func TestCodexExecutorCacheHelper_UsesDerivedSessionUUID(t *testing.T) {
	t.Parallel()

	executor := &CodexExecutor{}
	req := cliproxyexecutor.Request{
		Model:    "gpt-5.4",
		Payload:  []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}]}`),
		Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:derived-root"},
	}
	expectedKey := helps.DerivedSessionUUID("codex", req.Metadata)

	httpReq, body, err := executor.cacheHelper(context.Background(), sdktranslator.FormatOpenAI, "https://example.com/responses", req, []byte(`{"model":"gpt-5.4","stream":true}`), nil)
	if err != nil {
		t.Fatalf("cacheHelper error: %v", err)
	}
	if got := ojson.GetBytes(body, "prompt_cache_key").String(); got != expectedKey {
		t.Fatalf("prompt_cache_key = %q, want %q", got, expectedKey)
	}
	if got := httpReq.Header.Get("Session-Id"); got != expectedKey {
		t.Fatalf("Session-Id = %q, want %q", got, expectedKey)
	}
	if _, errParse := uuid.Parse(expectedKey); errParse != nil {
		t.Fatalf("derived prompt cache key %q is not a UUID: %v", expectedKey, errParse)
	}
}

func TestCodexPromptCacheHeaderSessions(t *testing.T) {
	for _, from := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatClaude} {
		for _, header := range []string{"X-Session-Id", "X-Session-Affinity"} {
			t.Run(from.String()+"/"+header, func(t *testing.T) {
				cacheKey := func(ctx context.Context, id string) string {
					t.Helper()
					req, opts := session.Enrich(cliproxyexecutor.Request{
						Model:   "gpt-6.3-astra",
						Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
					}, cliproxyexecutor.Options{SourceFormat: from, Headers: http.Header{header: {id}}})
					raw := []byte(`{"model":"gpt-6.3-astra","stream":true}`)
					httpReq, body, err := (&CodexExecutor{}).cacheHelper(ctx, from, "https://example.com/responses", req, raw, nil, opts.Headers)
					if err != nil {
						t.Fatal(err)
					}
					key := ojson.GetBytes(body, "prompt_cache_key").String()
					if _, errParse := uuid.Parse(key); errParse != nil || httpReq.Header.Get("Session-Id") != key {
						t.Fatalf("want matching cache UUID, got prompt_cache_key=%q Session-Id=%q", key, httpReq.Header.Get("Session-Id"))
					}
					wsBody, wsHeaders, errWS := applyCodexPromptCacheHeadersWithContext(ctx, from, req, raw, opts.Headers)
					if errWS != nil {
						t.Fatal(errWS)
					}
					if ojson.GetBytes(wsBody, "prompt_cache_key").String() != key || headerValueCaseInsensitive(wsHeaders, "session_id") != key {
						t.Fatalf("WebSocket body and session_id must match HTTP cache key %q", key)
					}
					return key
				}
				ctx := t.Context()
				first := cacheKey(ctx, "ses_one")
				if first != cacheKey(ctx, "ses_one") || first == cacheKey(ctx, "ses_two") {
					t.Fatal("keyless requests must have stable, distinct per-session cache keys")
				}
				caller := usage.WithAPIKey(ctx, "caller-a")
				key := cacheKey(caller, "ses_one")
				if key == cacheKey(caller, "ses_two") || key == cacheKey(usage.WithAPIKey(ctx, "caller-b"), "ses_one") {
					t.Fatal("cache keys must isolate both sessions and callers")
				}
			})
		}
	}
}

func TestCodexPromptCacheHeaderSessionPrecedence(t *testing.T) {
	ctx := t.Context()
	headers := http.Header{"X-Session-Id": {"ses_one"}}
	req, _ := session.Enrich(cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(`{"prompt_cache_key":"explicit"}`)}, cliproxyexecutor.Options{Headers: headers})
	for _, from := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatClaude} {
		if got, err := codexPromptCacheID(ctx, from, req, nil, headers); err != nil || got != "explicit" {
			t.Fatalf("%s explicit cache key lost: key=%q err=%v", from, got, err)
		}
	}
	req.Payload = nil
	claudeHeaders := http.Header{helps.ClaudeCodeSessionHeader: {"claude-session"}}
	want, errClaude := codexPromptCacheID(ctx, sdktranslator.FormatClaude, cliproxyexecutor.Request{Model: req.Model}, nil, claudeHeaders)
	if errClaude != nil || want == "" {
		t.Fatalf("missing Claude Code cache key: %v", errClaude)
	}
	claudeHeaders.Set("X-Session-Id", "ses_one")
	if got, err := codexPromptCacheID(ctx, sdktranslator.FormatClaude, req, nil, claudeHeaders); err != nil || got != want {
		t.Fatalf("Claude Code identity lost: key=%q err=%v", got, err)
	}
	for _, id := range []string{"", "lcp:v1:route", "user:shared", "clientreq:turn"} {
		if got, err := codexPromptCacheID(util.WithSessionID(ctx, id), sdktranslator.FormatOpenAI, req, nil, nil); err != nil || got != "" {
			t.Fatalf("cleared or non-session identity %q must not generate a cache key: key=%q err=%v", id, got, err)
		}
	}
	if got, err := codexPromptCacheID(ctx, sdktranslator.FormatOpenAIResponse, req, nil, headers); err != nil || got != "" {
		t.Fatalf("unexpected Responses cache key: key=%q err=%v", got, err)
	}
}

func TestCodexPromptCacheHeaderSessionBeforePayloadRules(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "gpt-6.3-astra"}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Headers: http.Header{"X-Session-Id": {"ses_example"}}}
	ctx := helps.EnsureSessionContext(t.Context(), opts, req.Payload)
	calls := 0
	ctx = helps.WithPayloadFinalizer(ctx, func(raw []byte) []byte {
		calls++
		doc := ojson.NewDoc(raw)
		if doc.Get("prompt_cache_key").String() == "" {
			t.Fatal("payload rules did not see the generated cache key")
		}
		_ = doc.Delete("prompt_cache_key")
		return doc.Bytes()
	})
	_, body, err := (&CodexExecutor{}).cacheHelper(ctx, opts.SourceFormat, "https://example.com/responses", req, []byte(`{"model":"gpt-6.3-astra"}`), nil, opts.Headers)
	if err != nil || calls != 1 || ojson.GetBytes(body, "prompt_cache_key").Exists() {
		t.Fatalf("payload filter must run once and remain final: calls=%d body=%s err=%v", calls, body, err)
	}
}

func TestCodexExecutorCacheHelper_ClaudeUsesClaudeCodeSessionID(t *testing.T) {
	executor := &CodexExecutor{}
	ctx := context.Background()
	url := "https://example.com/responses"
	rawJSON := []byte(`{"model":"gpt-5.4","stream":true}`)
	firstReq := cliproxyexecutor.Request{
		Model: "gpt-5.4-claude-cache-session",
		Payload: []byte(`{
			"model":"gpt-5.4",
			"metadata":{"user_id":"{\"device_id\":\"device-a\",\"account_uuid\":\"\",\"session_id\":\"cache-session-1\"}"},
			"messages":[{"role":"user","content":[{"type":"text","text":"first"}]}]
		}`),
	}
	secondReq := cliproxyexecutor.Request{
		Model: "gpt-5.4-claude-cache-session",
		Payload: []byte(`{
			"model":"gpt-5.4",
			"metadata":{"user_id":"{\"device_id\":\"device-b\",\"account_uuid\":\"\",\"session_id\":\"cache-session-1\"}"},
			"messages":[{"role":"user","content":[{"type":"text","text":"next"}]}]
		}`),
	}

	firstHTTPReq, _, err := executor.cacheHelper(ctx, sdktranslator.FromString("claude"), url, firstReq, rawJSON, nil)
	if err != nil {
		t.Fatalf("cacheHelper first error: %v", err)
	}
	secondHTTPReq, _, err := executor.cacheHelper(ctx, sdktranslator.FromString("claude"), url, secondReq, rawJSON, nil)
	if err != nil {
		t.Fatalf("cacheHelper second error: %v", err)
	}

	firstBody, errRead := io.ReadAll(firstHTTPReq.Body)
	if errRead != nil {
		t.Fatalf("read first request body: %v", errRead)
	}
	secondBody, errRead := io.ReadAll(secondHTTPReq.Body)
	if errRead != nil {
		t.Fatalf("read second request body: %v", errRead)
	}
	firstKey := ojson.GetBytes(firstBody, "prompt_cache_key").String()
	secondKey := ojson.GetBytes(secondBody, "prompt_cache_key").String()
	if firstKey == "" {
		t.Fatalf("first prompt_cache_key is empty; body=%s", string(firstBody))
	}
	if secondKey != firstKey {
		t.Fatalf("same Claude Code session_id produced different prompt_cache_key: first=%q second=%q", firstKey, secondKey)
	}
	if gotSession := firstHTTPReq.Header["Session-Id"]; len(gotSession) != 1 || gotSession[0] != firstKey {
		t.Fatalf("first Session-Id = %#v, want [%q]", gotSession, firstKey)
	}
	if gotSession := secondHTTPReq.Header["Session-Id"]; len(gotSession) != 1 || gotSession[0] != firstKey {
		t.Fatalf("second Session-Id = %#v, want [%q]", gotSession, firstKey)
	}
}

func TestCodexExecutorCacheHelper_ClaudeRejectsBareUserID(t *testing.T) {
	executor := &CodexExecutor{}
	req := cliproxyexecutor.Request{
		Model:   "gpt-5.4-claude-cache-bare-user",
		Payload: []byte(`{"model":"gpt-5.4","metadata":{"user_id":"same-user-across-chats"},"messages":[{"role":"user","content":[{"type":"text","text":"first"}]}]}`),
	}

	httpReq, _, err := executor.cacheHelper(context.Background(), sdktranslator.FromString("claude"), "https://example.com/responses", req, []byte(`{"model":"gpt-5.4","stream":true}`), nil)
	if err != nil {
		t.Fatalf("cacheHelper error: %v", err)
	}

	body, errRead := io.ReadAll(httpReq.Body)
	if errRead != nil {
		t.Fatalf("read request body: %v", errRead)
	}
	if got := ojson.GetBytes(body, "prompt_cache_key").String(); got != "" {
		t.Fatalf("bare metadata.user_id must not create prompt_cache_key, got %q; body=%s", got, string(body))
	}
	if got := httpReq.Header["Session-Id"]; len(got) != 0 {
		t.Fatalf("bare metadata.user_id must not create Session-Id, got %#v", got)
	}
	if got := httpReq.Header.Get("Session_id"); got != "" {
		t.Fatalf("bare metadata.user_id must not create Session_id, got %q", got)
	}
}

func TestApplyCodexHeadersUsesAccountHeaderForOAuth(t *testing.T) {
	httpReq := httptest.NewRequest("POST", "https://example.com/responses", nil)
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Metadata: map[string]any{"account_id": "acct-1"},
	}

	applyCodexHeaders(httpReq, auth, "oauth-token", true, nil)

	if got := httpReq.Header.Get("Chatgpt-Account-Id"); got != "acct-1" {
		t.Fatalf("Chatgpt-Account-Id = %q, want acct-1", got)
	}
}

func TestCodexIdentityConfuseKeepsClientBodySeparateFromUpstreamBody(t *testing.T) {
	cfg := &config.Config{
		Routing: config.RoutingConfig{Strategy: "fill-first"},
		Codex:   config.CodexConfig{IdentityConfuse: true},
	}
	auth := &cliproxyauth.Auth{ID: "auth-1", Provider: "codex"}
	clientBody := []byte(`{"model":"gpt-5-codex","prompt_cache_key":"cache-1"}`)

	upstreamBody, identityState := applyCodexIdentityConfuseBody(cfg, auth, clientBody, clientBody)
	expectedPromptCacheKey := codexIdentityConfuseUUID("auth-1", "prompt-cache", "cache-1")
	if identityState.promptCacheKey != expectedPromptCacheKey {
		t.Fatalf("identity prompt_cache_key = %q, want %q", identityState.promptCacheKey, expectedPromptCacheKey)
	}
	if gotKey := gjson.GetBytes(upstreamBody, "prompt_cache_key").String(); gotKey != expectedPromptCacheKey {
		t.Fatalf("upstream prompt_cache_key = %q, want %q", gotKey, expectedPromptCacheKey)
	}
	if gotKey := gjson.GetBytes(clientBody, "prompt_cache_key").String(); gotKey != "cache-1" {
		t.Fatalf("client prompt_cache_key = %q, want cache-1", gotKey)
	}
}

func TestCodexIdentityConfuseAutoEnablesAnyAndAgentRouter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		baseURL string
		want    bool
	}{
		{name: "any", baseURL: "https://anyrouter.top/v1", want: true},
		{name: "agent", baseURL: "https://agentrouter.org/v1", want: true},
		{name: "other", baseURL: "https://relay.example/v1", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Routing: config.RoutingConfig{Strategy: "fill-first"}}
			auth := &cliproxyauth.Auth{
				ID:       "auth-" + tc.name,
				Provider: "codex",
				Attributes: map[string]string{
					"base_url": tc.baseURL,
				},
			}
			clientBody := []byte(`{"model":"gpt-6-astra","prompt_cache_key":"switch-session"}`)

			upstreamBody, state := applyCodexIdentityConfuseBody(cfg, auth, clientBody, clientBody, true)
			if got := state.enabled; got != tc.want {
				t.Fatalf("identity enabled = %v, want %v", got, tc.want)
			}
			if tc.want {
				if got := gjson.GetBytes(upstreamBody, "prompt_cache_key").String(); got == "switch-session" {
					t.Fatalf("provider session identity was not isolated: %q", got)
				}
				return
			}
			if got := gjson.GetBytes(upstreamBody, "prompt_cache_key").String(); got != "switch-session" {
				t.Fatalf("unrelated provider session identity changed: %q", got)
			}
		})
	}
}

func TestCodexResponsesIdentityIsolationScope(t *testing.T) {
	cases := []struct {
		name string
		from sdktranslator.Format
		url  string
		want bool
	}{
		{name: "responses", from: sdktranslator.FormatOpenAIResponse, url: "https://anyrouter.top/v1/responses", want: true},
		{name: "compact", from: sdktranslator.FormatOpenAIResponse, url: "https://anyrouter.top/v1/responses/compact", want: false},
		{name: "image", from: sdktranslator.Format("openai-image"), url: "https://anyrouter.top/v1/responses", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexResponsesIdentityIsolationEligible(tc.from, tc.url); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCodexIdentityConfuseUsesGeneratedPromptCacheKeyAndRestoresMetadata(t *testing.T) {
	cfg := &config.Config{Routing: config.RoutingConfig{Strategy: "round-robin"}}
	auth := &cliproxyauth.Auth{
		ID:       "auth-generated",
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": "https://anyrouter.top/v1",
		},
	}
	clientBody := []byte(`{"model":"gpt-6-astra","client_metadata":{"x-codex-installation-id":"install-1","session_id":"session-1","thread_id":"thread-1","turn_id":"turn-1","x-codex-window-id":"session-1:10","x-codex-turn-metadata":"{\"turn_id\":\"turn-1\",\"window_id\":\"session-1:10\"}"}}`)
	rawBody := []byte(`{"model":"gpt-6-astra","prompt_cache_key":"generated-session","client_metadata":{"x-codex-installation-id":"install-1","session_id":"session-1","thread_id":"thread-1","turn_id":"turn-1","x-codex-window-id":"session-1:10","x-codex-turn-metadata":"{\"turn_id\":\"turn-1\",\"window_id\":\"session-1:10\"}"}}`)

	upstreamBody, state := applyCodexIdentityConfuseBody(cfg, auth, clientBody, rawBody, true)
	generatedKey := gjson.GetBytes(upstreamBody, "prompt_cache_key").String()
	if generatedKey == "" || generatedKey == "generated-session" {
		t.Fatalf("generated prompt_cache_key = %q", generatedKey)
	}
	if got := gjson.GetBytes(upstreamBody, "client_metadata.x-codex-installation-id").String(); got == "install-1" || got == "" {
		t.Fatalf("installation id was not isolated: %q", got)
	}
	if got := gjson.GetBytes(upstreamBody, "client_metadata.x-codex-window-id").String(); got == "session-1:10" || got == "" {
		t.Fatalf("window id was not isolated: %q", got)
	}

	response := []byte(`{"type":"response.completed","prompt_cache_key":"` + generatedKey + `","client_metadata":{"x-codex-installation-id":"` + gjson.GetBytes(upstreamBody, "client_metadata.x-codex-installation-id").String() + `","session_id":"` + gjson.GetBytes(upstreamBody, "client_metadata.session_id").String() + `","thread_id":"` + gjson.GetBytes(upstreamBody, "client_metadata.thread_id").String() + `","turn_id":"` + gjson.GetBytes(upstreamBody, "client_metadata.turn_id").String() + `","x-codex-window-id":"` + gjson.GetBytes(upstreamBody, "client_metadata.x-codex-window-id").String() + `"}}`)
	restored := applyCodexIdentityExposeResponsePayload(response, state)
	for _, want := range []string{"generated-session", "install-1", "session-1", "thread-1", "turn-1", "session-1:10"} {
		if !bytes.Contains(restored, []byte(want)) {
			t.Fatalf("restored response missing %q: %s", want, restored)
		}
	}
	if bytes.Contains(restored, []byte(generatedKey)) {
		t.Fatalf("restored response still exposes generated key: %s", restored)
	}
}

func TestCodexExecutorCacheHelper_ClaudeUsesSessionHeader(t *testing.T) {
	executor := &CodexExecutor{}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	ginCtx.Request.Header.Set(helps.ClaudeCodeSessionHeader, "cache-session-header")
	ctx := context.WithValue(context.Background(), "gin", ginCtx)

	firstReq := cliproxyexecutor.Request{
		Model:   "gpt-5.4-claude-cache-header",
		Payload: []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":[{"type":"text","text":"first"}]}]}`),
	}
	secondReq := cliproxyexecutor.Request{
		Model:   "gpt-5.4-claude-cache-header",
		Payload: []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":[{"type":"text","text":"next"}]}]}`),
	}
	rawJSON := []byte(`{"model":"gpt-5.4","stream":true}`)
	url := "https://example.com/responses"

	firstHTTPReq, _, err := executor.cacheHelper(ctx, sdktranslator.FromString("claude"), url, firstReq, rawJSON, nil)
	if err != nil {
		t.Fatalf("cacheHelper first error: %v", err)
	}
	secondHTTPReq, _, err := executor.cacheHelper(ctx, sdktranslator.FromString("claude"), url, secondReq, rawJSON, nil)
	if err != nil {
		t.Fatalf("cacheHelper second error: %v", err)
	}

	firstBody, errRead := io.ReadAll(firstHTTPReq.Body)
	if errRead != nil {
		t.Fatalf("read first request body: %v", errRead)
	}
	secondBody, errRead := io.ReadAll(secondHTTPReq.Body)
	if errRead != nil {
		t.Fatalf("read second request body: %v", errRead)
	}
	firstKey := ojson.GetBytes(firstBody, "prompt_cache_key").String()
	secondKey := ojson.GetBytes(secondBody, "prompt_cache_key").String()
	if firstKey == "" {
		t.Fatalf("first prompt_cache_key is empty; body=%s", string(firstBody))
	}
	if secondKey != firstKey {
		t.Fatalf("same Claude Code session header produced different prompt_cache_key: first=%q second=%q", firstKey, secondKey)
	}
}

func TestCodexExecutorCacheHelper_ClaudeAgentScopeUsesResolvedModelAcrossHTTPAndWebsocket(t *testing.T) {
	executor := &CodexExecutor{}
	url := "https://example.com/responses"
	req := cliproxyexecutor.Request{
		Model:   "requested-alias-high",
		Payload: []byte(`{"model":"requested-alias","messages":[{"role":"user","content":"hello"}]}`),
	}
	rootHeaders := http.Header{}
	rootHeaders.Set(helps.ClaudeCodeSessionHeader, "resolved-model-session")
	childHeaders := rootHeaders.Clone()
	childHeaders.Set(helps.ClaudeCodeAgentHeader, "agent-a")
	rawJSON := []byte(`{"model":"gpt-5.4","stream":true}`)

	rootRequest, _, errRoot := executor.cacheHelper(context.Background(), sdktranslator.FromString("claude"), url, req, rawJSON, nil, rootHeaders)
	if errRoot != nil {
		t.Fatalf("root cacheHelper error: %v", errRoot)
	}
	rootBody, errReadRoot := io.ReadAll(rootRequest.Body)
	if errReadRoot != nil {
		t.Fatalf("read root body: %v", errReadRoot)
	}
	rootKey := ojson.GetBytes(rootBody, "prompt_cache_key").String()

	childRequest, _, errChild := executor.cacheHelper(context.Background(), sdktranslator.FromString("claude"), url, req, rawJSON, nil, childHeaders)
	if errChild != nil {
		t.Fatalf("child cacheHelper error: %v", errChild)
	}
	childBody, errReadChild := io.ReadAll(childRequest.Body)
	if errReadChild != nil {
		t.Fatalf("read child body: %v", errReadChild)
	}
	childKey := ojson.GetBytes(childBody, "prompt_cache_key").String()
	if rootKey == "" || childKey == "" || rootKey == childKey {
		t.Fatalf("agent prompt keys are not isolated: root=%q child=%q", rootKey, childKey)
	}

	aliasReq := req
	aliasReq.Model = "another-local-alias-low"
	aliasRequest, _, errAlias := executor.cacheHelper(context.Background(), sdktranslator.FromString("claude"), url, aliasReq, rawJSON, nil, childHeaders)
	if errAlias != nil {
		t.Fatalf("alias cacheHelper error: %v", errAlias)
	}
	aliasBody, errReadAlias := io.ReadAll(aliasRequest.Body)
	if errReadAlias != nil {
		t.Fatalf("read alias body: %v", errReadAlias)
	}
	if aliasKey := ojson.GetBytes(aliasBody, "prompt_cache_key").String(); aliasKey != childKey {
		t.Fatalf("resolved model key fragmented by request alias: first=%q alias=%q", childKey, aliasKey)
	}

	websocketBody, _, errWebsocket := applyCodexPromptCacheHeadersWithContext(context.Background(), sdktranslator.FromString("claude"), aliasReq, rawJSON, childHeaders)
	if errWebsocket != nil {
		t.Fatalf("websocket prompt cache error: %v", errWebsocket)
	}
	if websocketKey := ojson.GetBytes(websocketBody, "prompt_cache_key").String(); websocketKey != childKey {
		t.Fatalf("HTTP/WebSocket prompt keys differ: http=%q websocket=%q", childKey, websocketKey)
	}
}

func TestApplyCodexHeadersKeepsSessionIDAlignedWithPromptCacheKey(t *testing.T) {
	executor := &CodexExecutor{}
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"header:Session_id": "custom-session-id",
	}}
	req, body, _, err := executor.cacheHelperForAuth(
		context.Background(),
		sdktranslator.FormatOpenAI,
		"https://example.com/responses",
		auth,
		cliproxyexecutor.Request{Model: "gpt-5.6-sol", Payload: []byte(`{"prompt_cache_key":"cache-session"}`)},
		[]byte(`{"prompt_cache_key":"cache-session"}`),
		[]byte(`{"model":"gpt-5.6-sol"}`),
	)
	if err != nil {
		t.Fatalf("cacheHelper error: %v", err)
	}
	applyCodexHeaders(req, auth, "token", true, executor.cfg)
	promptCacheKey := gjson.GetBytes(body, "prompt_cache_key").String()
	if got := req.Header.Get("Session_id"); got != promptCacheKey {
		t.Fatalf("Session_id = %q, want prompt_cache_key %q", got, promptCacheKey)
	}
}
