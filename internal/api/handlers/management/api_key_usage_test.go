package management

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func sumRecentRequestBuckets(buckets []coreauth.RecentRequestBucket) (int64, int64) {
	var success int64
	var failed int64
	for _, bucket := range buckets {
		success += bucket.Success
		failed += bucket.Failed
	}
	return success, failed
}

func attachTestRequestLogSnapshot(t *testing.T, h *Handler, dir string) {
	t.Helper()
	index, err := newRequestLogIndexManager(dir, requestLogIndexManagerOptions{RetentionDays: func() int { return 7 }})
	if err != nil {
		t.Fatalf("new request log snapshot: %v", err)
	}
	h.requestLogIndex = index
	t.Cleanup(func() {
		if err := index.Close(); err != nil {
			t.Errorf("close request log snapshot: %v", err)
		}
	})
}

func TestGetAPIKeyUsage_IncludesPersistedRequestLogCounts(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "codex-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "codex-key",
			"base_url": "https://codex.example.com",
		},
	}); err != nil {
		t.Fatalf("register codex auth: %v", err)
	}

	logsDir := t.TempDir()
	store, err := openRequestLogStore(logsDir)
	if err != nil {
		t.Fatalf("open request log store: %v", err)
	}
	defer store.close()
	now := time.Now()
	for _, row := range []struct {
		id      string
		success int
	}{
		{id: "ok-1", success: 1},
		{id: "fail-1", success: 0},
	} {
		_, err := store.db.ExecContext(context.Background(), `INSERT INTO request_log_entries (id, name, raw_log_path, size, modified, timestamp_text, timestamp_unix, provider, auth_id, status, success, has_error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, row.id, row.id+".log", row.id+".log", 1, now.Unix(), now.Format(time.RFC3339Nano), now.Unix(), "codex", "codex-auth", 200, row.success, boolInt(row.success == 0), now.Unix(), now.Unix())
		if err != nil {
			t.Fatalf("insert request log row: %v", err)
		}
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetLogDirectory(logsDir)
	attachTestRequestLogSnapshot(t, h, logsDir)

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	ginCtx.Request = req
	h.GetAPIKeyUsage(ginCtx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}

	entry := payload["codex"]["https://codex.example.com|codex-key"]
	if entry.Success != 1 || entry.Failed != 1 {
		t.Fatalf("persisted totals = %d/%d, want 1/1", entry.Success, entry.Failed)
	}
	success, failed := sumRecentRequestBuckets(entry.RecentRequests)
	if success != 1 || failed != 1 {
		t.Fatalf("persisted recent totals = %d/%d, want 1/1", success, failed)
	}
}

func TestGetAPIKeyUsagePrefersEqualSizedLiveOutcomeOverPersistedRequestOutcome(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(nil, nil, nil)
	for _, auth := range []*coreauth.Auth{
		{ID: "first-auth", Provider: "media-image-relay", Attributes: map[string]string{"auth_kind": "api_key", "api_key": "first-key", "base_url": "https://images.example/v1", "provider_name": "Image Relay"}},
		{ID: "second-auth", Provider: "media-image-relay", Attributes: map[string]string{"auth_kind": "api_key", "api_key": "second-key", "base_url": "https://images.example/v1", "provider_name": "Image Relay"}},
	} {
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}
	}
	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "first-auth", Provider: "media-image-relay", Model: "image", Success: false})
	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "second-auth", Provider: "media-image-relay", Model: "image", Success: true})

	logsDir := t.TempDir()
	store, err := openRequestLogStore(logsDir)
	if err != nil {
		t.Fatalf("open request log store: %v", err)
	}
	now := time.Now()
	_, err = store.db.ExecContext(context.Background(), `INSERT INTO request_log_entries (id, name, raw_log_path, size, modified, timestamp_text, timestamp_unix, provider, provider_name, auth_id, upstream_url, status, success, has_error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "retry-request", "retry-request.log", "retry-request.log", 1, now.Unix(), now.Format(time.RFC3339Nano), now.Unix(), "media-image-relay", "Image Relay", "first-auth", "https://images.example/v1/images/generations", 200, 1, 0, now.Unix(), now.Unix())
	if err != nil {
		t.Fatalf("insert persisted request: %v", err)
	}
	if err := store.close(); err != nil {
		t.Fatalf("close request log store: %v", err)
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetLogDirectory(logsDir)
	attachTestRequestLogSnapshot(t, h, logsDir)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)

	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	first := payload["image relay"]["https://images.example/v1|first-key"]
	second := payload["image relay"]["https://images.example/v1|second-key"]
	if first.Success != 0 || first.Failed != 1 || second.Success != 1 || second.Failed != 0 {
		t.Fatalf("live retry outcomes overwritten by persisted final result: first=%#v second=%#v", first, second)
	}
}

func TestUniqueAPIKeyUsageProtocolBaseMatch_AllowsUniqueNamedDefaultBase(t *testing.T) {
	lookup := map[string]apiKeyUsageLookupKey{
		"current": {Provider: "new relay", Protocol: "claude", Composite: "|new-key"},
	}
	got, ok := uniqueAPIKeyUsageProtocolBaseMatch(lookup, apiKeyUsageHistoricalIdentity{
		Provider: "old relay", Protocol: "claude", UpstreamURL: "https://api.anthropic.com/v1/messages",
	})
	if !ok || got.Provider != "new relay" {
		t.Fatalf("default-base match = %#v, %v", got, ok)
	}
}

func TestGetAPIKeyUsage_RetainsNamedProviderHistoryAfterAPIKeyChange(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "old-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "old-key",
			"base_url": "https://relay.example.com",
		},
	}); err != nil {
		t.Fatalf("register retained old auth: %v", err)
	}
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "new-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":       "new-key",
			"base_url":      "https://relay.example.com",
			"provider_name": "Relay A",
		},
	}); err != nil {
		t.Fatalf("register current auth: %v", err)
	}

	logsDir := t.TempDir()
	store, err := openRequestLogStore(logsDir)
	if err != nil {
		t.Fatalf("open request log store: %v", err)
	}
	now := time.Now()
	_, err = store.db.ExecContext(context.Background(), `INSERT INTO request_log_entries (id, name, raw_log_path, size, modified, timestamp_text, timestamp_unix, provider, provider_name, auth_id, upstream_url, status, success, has_error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "old-request", "old-request.log", "old-request.log", 1, now.Unix(), now.Format(time.RFC3339Nano), now.Unix(), "codex", "Old Relay Name", "old-auth", "https://relay.example.com/v1/responses", 200, 1, 0, now.Unix(), now.Unix())
	if err != nil {
		t.Fatalf("insert historical request: %v", err)
	}
	if err := store.close(); err != nil {
		t.Fatalf("close request log store: %v", err)
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetLogDirectory(logsDir)
	attachTestRequestLogSnapshot(t, h, logsDir)

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	entry := payload["relay a"]["https://relay.example.com|new-key"]
	if entry.Success != 1 || entry.Failed != 0 {
		t.Fatalf("history after key change = %d/%d, want 1/0", entry.Success, entry.Failed)
	}
}

func TestGetAPIKeyUsage_IncludesPersistedSuccessAndFailureDetails(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "codex-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "codex-key",
			"base_url": "https://codex.example.com",
		},
	}); err != nil {
		t.Fatalf("register codex auth: %v", err)
	}

	logsDir := t.TempDir()
	store, err := openRequestLogStore(logsDir)
	if err != nil {
		t.Fatalf("open request log store: %v", err)
	}
	defer store.close()
	now := time.Now()
	insertUsageRow := func(id, upstreamModel string, status int, success int, errorPreview string) {
		t.Helper()
		_, err := store.db.ExecContext(context.Background(), `INSERT INTO request_log_entries (id, name, raw_log_path, size, modified, timestamp_text, timestamp_unix, provider, auth_id, status, success, has_error, model, upstream_model, error_preview, error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, id+".log", id+".log", 1, now.Unix(), now.Format(time.RFC3339Nano), now.Unix(), "codex", "codex-auth", status, success, boolInt(success == 0), upstreamModel, upstreamModel, errorPreview, errorPreview, now.Unix(), now.Unix())
		if err != nil {
			t.Fatalf("insert request log row %s: %v", id, err)
		}
	}

	insertUsageRow("ok-gpt-1", "gpt-5", 200, 1, "")
	insertUsageRow("ok-gpt-2", "gpt-5", 200, 1, "")
	insertUsageRow("ok-gemini-1", "gemini-2.5-pro", 200, 1, "")
	insertUsageRow("fail-empty-1", "minimaxai/minimax-m2.7", 500, 0, "empty_stream")
	insertUsageRow("fail-empty-2", "minimaxai/minimax-m2.7", 500, 0, "empty_stream")
	insertUsageRow("fail-empty-3", "minimaxai/minimax-m2.7", 500, 0, "empty_stream")
	insertUsageRow("fail-rate-1", "qwen/qwen3", 429, 0, "rate limit")
	insertUsageRow("fail-rate-2", "qwen/qwen3", 429, 0, "rate limit")
	for i := 0; i < 11; i++ {
		insertUsageRow(fmt.Sprintf("fail-single-%02d", i), fmt.Sprintf("model-%02d", i), 500+i, 0, fmt.Sprintf("single error %02d", i))
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetLogDirectory(logsDir)
	attachTestRequestLogSnapshot(t, h, logsDir)

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	ginCtx.Request = req
	h.GetAPIKeyUsage(ginCtx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}

	entry := payload["codex"]["https://codex.example.com|codex-key"]
	if len(entry.SuccessDetails) != 2 {
		t.Fatalf("success details len = %d, want 2: %#v", len(entry.SuccessDetails), entry.SuccessDetails)
	}
	if entry.SuccessDetails[0].Model != "gpt-5" || entry.SuccessDetails[0].Status != 200 || entry.SuccessDetails[0].Count != 2 {
		t.Fatalf("first success detail = %#v, want gpt-5/200/2", entry.SuccessDetails[0])
	}
	if len(entry.FailureDetails) != 10 {
		t.Fatalf("failure details len = %d, want 10: %#v", len(entry.FailureDetails), entry.FailureDetails)
	}
	if entry.FailureDetails[0].Model != "minimaxai/minimax-m2.7" || entry.FailureDetails[0].Status != 500 || entry.FailureDetails[0].Error != "empty_stream" || entry.FailureDetails[0].Count != 3 {
		t.Fatalf("first failure detail = %#v, want minimax/500/empty_stream/3", entry.FailureDetails[0])
	}
	if entry.FailureDetails[1].Model != "qwen/qwen3" || entry.FailureDetails[1].Status != 429 || entry.FailureDetails[1].Error != "rate limit" || entry.FailureDetails[1].Count != 2 {
		t.Fatalf("second failure detail = %#v, want qwen/429/rate limit/2", entry.FailureDetails[1])
	}
}

func TestRequestLogStoreAPIKeyUsageDetailsPreferClientModel(t *testing.T) {
	logsDir := t.TempDir()
	store, err := openRequestLogStore(logsDir)
	if err != nil {
		t.Fatalf("open request log store: %v", err)
	}
	defer store.close()

	now := time.Now()
	insert := func(id string, status, success int, errorPreview string) {
		t.Helper()
		_, err := store.db.ExecContext(context.Background(), `INSERT INTO request_log_entries (id, name, raw_log_path, size, modified, timestamp_text, timestamp_unix, provider, auth_id, status, success, has_error, model, upstream_model, error_preview, error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, id+".log", id+".log", 1, now.Unix(), now.Format(time.RFC3339Nano), now.Unix(), "media-image", "media-auth", status, success, boolInt(success == 0), "public-image", "vendor-image-v2", errorPreview, errorPreview, now.Unix(), now.Unix())
		if err != nil {
			t.Fatalf("insert request log row %s: %v", id, err)
		}
	}
	insert("media-success", 200, 1, "")
	insert("media-failure", 500, 0, "fixture failure")

	usage, err := store.apiKeyUsageByAuthID(context.Background(), now, nil)
	if err != nil {
		t.Fatalf("api key usage: %v", err)
	}
	entry := usage["media-auth"]
	if len(entry.SuccessDetails) != 1 || entry.SuccessDetails[0].Model != "public-image" {
		t.Fatalf("success details = %#v, want client model public-image", entry.SuccessDetails)
	}
	if len(entry.FailureDetails) != 1 || entry.FailureDetails[0].Model != "public-image" {
		t.Fatalf("failure details = %#v, want client model public-image", entry.FailureDetails)
	}
}

func TestGetAPIKeyUsage_GroupsByProviderAndAPIKey(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "codex-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "codex-key",
			"base_url": "https://codex.example.com",
		},
	}); err != nil {
		t.Fatalf("register codex auth: %v", err)
	}
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "claude-auth",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "claude-key",
			"base_url": "https://claude.example.com",
		},
	}); err != nil {
		t.Fatalf("register claude auth: %v", err)
	}

	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "codex-auth", Provider: "codex", Model: "gpt-5", Success: true})
	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "codex-auth", Provider: "codex", Model: "gpt-5", Success: false})
	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "claude-auth", Provider: "claude", Model: "claude-4", Success: true})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	ginCtx.Request = req
	h.GetAPIKeyUsage(ginCtx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}

	codexEntry := payload["codex"]["https://codex.example.com|codex-key"]
	if codexEntry.Success != 1 || codexEntry.Failed != 1 {
		t.Fatalf("codex totals = %d/%d, want 1/1", codexEntry.Success, codexEntry.Failed)
	}
	if len(codexEntry.RecentRequests) != 20 {
		t.Fatalf("codex buckets len = %d, want 20", len(codexEntry.RecentRequests))
	}
	codexSuccess, codexFailed := sumRecentRequestBuckets(codexEntry.RecentRequests)
	if codexSuccess != 1 || codexFailed != 1 {
		t.Fatalf("codex totals = %d/%d, want 1/1", codexSuccess, codexFailed)
	}

	claudeEntry := payload["claude"]["https://claude.example.com|claude-key"]
	if claudeEntry.Success != 1 || claudeEntry.Failed != 0 {
		t.Fatalf("claude totals = %d/%d, want 1/0", claudeEntry.Success, claudeEntry.Failed)
	}
	if len(claudeEntry.RecentRequests) != 20 {
		t.Fatalf("claude buckets len = %d, want 20", len(claudeEntry.RecentRequests))
	}
	claudeSuccess, claudeFailed := sumRecentRequestBuckets(claudeEntry.RecentRequests)
	if claudeSuccess != 1 || claudeFailed != 0 {
		t.Fatalf("claude totals = %d/%d, want 1/0", claudeSuccess, claudeFailed)
	}
}

func TestGetAPIKeyUsage_GroupsNativeProviderByConfiguredName(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "relay-auth",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":       "relay-key",
			"base_url":      "https://relay.example.com",
			"provider_name": "Relay A",
		},
	}); err != nil {
		t.Fatalf("register relay auth: %v", err)
	}
	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "relay-auth", Provider: "claude", Model: "claude-4", Success: true})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if _, exists := payload["claude"]; exists {
		t.Fatalf("unexpected protocol provider bucket in payload: %#v", payload)
	}
	entry := payload["relay a"]["https://relay.example.com|relay-key"]
	if entry.Success != 1 || entry.Failed != 0 {
		t.Fatalf("relay totals = %d/%d, want 1/0", entry.Success, entry.Failed)
	}
}

func TestGetAPIKeyUsage_GroupsOpenAICompatibleByCompatName(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "vast-auth",
		Provider: "openai-compatible-vast",
		Attributes: map[string]string{
			"api_key":     "vast-key",
			"base_url":    "https://www.vastnum.com/v1",
			"compat_name": "VAST",
		},
	}); err != nil {
		t.Fatalf("register vast auth: %v", err)
	}

	manager.MarkResult(context.Background(), coreauth.Result{AuthID: "vast-auth", Provider: "openai-compatible-vast", Model: "gpt-5", Success: true})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	ginCtx.Request = req
	h.GetAPIKeyUsage(ginCtx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}

	if _, exists := payload["openai-compatible-vast"]; exists {
		t.Fatalf("unexpected namespaced provider bucket in payload: %#v", payload)
	}
	vastBucket, exists := payload["vast"]
	if !exists {
		t.Fatalf("missing compat provider bucket in payload: %#v", payload)
	}
	vastEntry := vastBucket["https://www.vastnum.com/v1|vast-key"]
	if vastEntry.Success != 1 || vastEntry.Failed != 0 {
		t.Fatalf("vast totals = %d/%d, want 1/0", vastEntry.Success, vastEntry.Failed)
	}
}

func TestGetAPIKeyUsageSnapshotDoesNotWaitForBlockedScan(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	writeSnapshotRequestLog(t, dir, "usage-baseline001", "auth-shared", time.Now().Add(-time.Minute), 200)
	var block atomic.Bool
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	index := newTestRequestLogIndexManager(t, dir, requestLogIndexManagerOptions{
		RetentionDays: func() int { return 7 },
		ScanHook: func(ctx context.Context) error {
			if !block.Load() {
				return nil
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	waitForRequestLogManager(t, index, func(status requestLogSyncStatus) bool {
		return !status.Syncing && !status.LastSyncedAt.IsZero()
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	authManager := coreauth.NewManager(nil, nil, nil)
	if _, err := authManager.Register(context.Background(), &coreauth.Auth{
		ID:       "auth-shared",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "shared-key",
			"base_url": "https://relay.example.com",
		},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{RequestLogRetentionDays: 7}, authManager)
	h.SetLogDirectory(dir)
	h.requestLogIndex = index

	writeSnapshotRequestLog(t, dir, "usage-pending002", "auth-shared", time.Now(), 200)
	block.Store(true)
	index.TriggerSync()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("blocked usage scan did not start")
	}

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	started := time.Now()
	h.GetAPIKeyUsage(ginCtx)
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("usage snapshot waited %s for blocked scan", elapsed)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	entry := payload["claude"]["https://relay.example.com|shared-key"]
	if entry.Success != 1 || entry.Failed != 0 {
		t.Fatalf("snapshot usage = %d/%d, want 1/0", entry.Success, entry.Failed)
	}
	if rec.Header().Get("X-Request-Log-Syncing") != "true" || rec.Header().Get("X-Request-Log-Last-Synced-At") == "" {
		t.Fatalf("usage sync headers = %#v", rec.Header())
	}
}

func TestGetAPIKeyUsageSnapshotRetentionZeroIncludesOldRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	writeSnapshotRequestLog(t, dir, "usage-old001", "auth-old", time.Now().AddDate(0, 0, -30), 200)
	index := newTestRequestLogIndexManager(t, dir, requestLogIndexManagerOptions{RetentionDays: func() int { return 0 }})
	waitForRequestLogManager(t, index, func(status requestLogSyncStatus) bool {
		return !status.Syncing && !status.LastSyncedAt.IsZero()
	})

	authManager := coreauth.NewManager(nil, nil, nil)
	if _, err := authManager.Register(context.Background(), &coreauth.Auth{
		ID:       "auth-old",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key": "old-key",
		},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{RequestLogRetentionDays: 0}, authManager)
	h.SetLogDirectory(dir)
	h.requestLogIndex = index

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	entry := payload["claude"]["|old-key"]
	if entry.Success != 1 {
		t.Fatalf("retention 0 usage = %#v, want old row included", entry)
	}
	if rec.Header().Get("X-Request-Log-Retention-Days") != "0" {
		t.Fatalf("retention header = %q, want 0", rec.Header().Get("X-Request-Log-Retention-Days"))
	}
}

func TestGetAPIKeyUsageRetainsIndexedMediaHistoryAfterProviderEdit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logsDir := t.TempDir()
	stamp, timestamp := requestLogTestTimestamp(0)
	logPath := filepath.Join(logsDir, fmt.Sprintf("v1-images-generations-%s-media-history.log", stamp))
	content := strings.Join([]string{
		"=== REQUEST INFO ===",
		"Timestamp: " + timestamp,
		"URL: /v1/images/generations",
		"Method: POST",
		"",
		"=== REQUEST BODY ===",
		`{"model":"old-public-image","prompt":"history"}`,
		"",
		"=== API REQUEST 1 ===",
		"Upstream URL: https://images.example/v1/images/generations",
		"HTTP Method: POST",
		"Auth: provider=media-image-old-images, provider_name=Old%20Images, auth_id=stable-media-auth, type=api_key, encoding=url",
		"",
		"Body:",
		`{"model":"upstream-image","prompt":"history"}`,
		"",
		"=== API RESPONSE 1 ===",
		"Status: 200",
		"",
		`{"data":[{"url":"https://images.example/result.png"}]}`,
		"",
		"=== RESPONSE ===",
		"Status: 200",
		"Content-Type: application/json",
		"",
		`{"data":[{"url":"https://images.example/result.png"}]}`,
	}, "\n")
	if err := os.WriteFile(logPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write media request log: %v", err)
	}

	index := newTestRequestLogIndexManager(t, logsDir, requestLogIndexManagerOptions{RetentionDays: func() int { return 7 }})
	waitForRequestLogManager(t, index, func(status requestLogSyncStatus) bool {
		return !status.Syncing && !status.LastSyncedAt.IsZero()
	})

	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "stable-media-auth",
		Provider: "media-image-new-images",
		Attributes: map[string]string{
			"auth_kind": "api_key", "api_key": "new-key", "base_url": "https://images.example/v1",
			"media_kind": "image", "media_provider_name": "New Images", "provider_name": "New Images",
		},
	}); err != nil {
		t.Fatalf("register current media auth: %v", err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{RequestLogRetentionDays: 7}, manager)
	h.SetLogDirectory(logsDir)
	h.requestLogIndex = index

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	entry := payload["new images"]["https://images.example/v1|new-key"]
	if entry.Success != 1 || entry.Failed != 0 {
		t.Fatalf("media history after edit = %d/%d, want 1/0", entry.Success, entry.Failed)
	}
}

func TestUniqueAPIKeyUsageProtocolBaseMatchDoesNotAttachDeletedMediaProviderHistory(t *testing.T) {
	lookup := map[string]apiKeyUsageLookupKey{
		"current": {
			Provider: "current images", Protocol: "media-image-current-images",
			BaseURL: "https://images.example/v1", Composite: "https://images.example/v1|current-key",
		},
	}
	if got, ok := uniqueAPIKeyUsageProtocolBaseMatch(lookup, apiKeyUsageHistoricalIdentity{
		Provider: "deleted images", Protocol: "media-image-deleted-images",
		UpstreamURL: "https://images.example/v1/images/generations",
	}); ok {
		t.Fatalf("deleted media history matched current provider: %#v", got)
	}
}

func TestGetAPIKeyUsageIncludesNoKeyMediaProvider(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "public-audio-auth",
		Provider: "media-audio-public-audio",
		Attributes: map[string]string{
			"auth_kind": "api_key", "base_url": "https://audio.example/v1",
			"media_kind": "audio", "media_provider_name": "Public Audio", "provider_name": "Public Audio",
		},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register no-key media auth: %v", err)
	}
	manager.MarkResult(context.Background(), coreauth.Result{
		AuthID: auth.ID, Provider: auth.Provider, Model: "speech", Success: true,
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{}, manager)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	entry := payload["public audio"]["https://audio.example/v1|"]
	if entry.Success != 1 || entry.Failed != 0 {
		t.Fatalf("no-key media totals = %d/%d, want 1/0; payload=%#v", entry.Success, entry.Failed, payload)
	}
}

func TestGetAPIKeyUsageReportsPendingManagementConfigReload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, manager)
	h.reloadGeneration = 4
	h.appliedReloadGeneration = 3

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)

	if got := rec.Header().Get("X-Config-Reload-Pending"); got != "true" {
		t.Fatalf("X-Config-Reload-Pending = %q, want true", got)
	}

	h.appliedReloadGeneration = 4
	rec = httptest.NewRecorder()
	ginCtx, _ = gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)
	if got := rec.Header().Get("X-Config-Reload-Pending"); got != "false" {
		t.Fatalf("X-Config-Reload-Pending = %q, want false", got)
	}
}

func TestGetAPIKeyUsageReportsSettledAfterManagementConfigReloadFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, coreauth.NewManager(nil, nil, nil))
	h.reloadGeneration = 4
	h.appliedReloadGeneration = 3
	h.failedReloadGeneration = 4

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)

	if got := rec.Header().Get("X-Config-Reload-Pending"); got != "false" {
		t.Fatalf("X-Config-Reload-Pending = %q, want false after reload failure settled", got)
	}
}

func TestUniqueAPIKeyUsageProtocolBaseMatchRejectsMultipleKeysInSameProvider(t *testing.T) {
	lookup := map[string]apiKeyUsageLookupKey{
		"first":  {Provider: "relay", Protocol: "claude", BaseURL: "https://relay.example/v1", Composite: "https://relay.example/v1|first-key"},
		"second": {Provider: "relay", Protocol: "claude", BaseURL: "https://relay.example/v1", Composite: "https://relay.example/v1|second-key"},
	}
	if got, ok := uniqueAPIKeyUsageProtocolBaseMatch(lookup, apiKeyUsageHistoricalIdentity{
		Provider: "relay", Protocol: "claude", UpstreamURL: "https://relay.example/v1/messages",
	}); ok {
		t.Fatalf("ambiguous protocol/base history matched arbitrary key: %#v", got)
	}
}

func TestUniqueAPIKeyUsageProviderMatchDoesNotAssignHistoryToConcreteSingleKey(t *testing.T) {
	lookup := map[string]apiKeyUsageLookupKey{
		"new-auth": {Provider: "relay", Protocol: "claude", BaseURL: "https://relay.example/v1", Composite: "https://relay.example/v1|new-key"},
	}
	if got, ok := uniqueAPIKeyUsageProviderMatch(lookup, "relay"); ok {
		t.Fatalf("provider-only history matched unrelated concrete key: %#v", got)
	}
}

func TestUniqueAPIKeyUsageProviderMatchRejectsMultipleKeys(t *testing.T) {
	lookup := map[string]apiKeyUsageLookupKey{
		"first":  {Provider: "relay", Protocol: "claude", BaseURL: "https://first.example/v1", Composite: "https://first.example/v1|first-key"},
		"second": {Provider: "relay", Protocol: "claude", BaseURL: "https://second.example/v1", Composite: "https://second.example/v1|second-key"},
	}
	if got, ok := uniqueAPIKeyUsageProviderMatch(lookup, "relay"); ok {
		t.Fatalf("ambiguous provider history matched arbitrary key: %#v", got)
	}
}

func TestGetAPIKeyUsageKeepsAmbiguousNativeHistoryAtProviderLevel(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(nil, nil, nil)
	for _, auth := range []*coreauth.Auth{
		{
			ID:       "current-first-auth",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":       "first-key",
				"base_url":      "https://relay.example/v1",
				"provider_name": "Relay A",
			},
		},
		{
			ID:       "current-second-auth",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":       "second-key",
				"base_url":      "https://relay.example/v1",
				"provider_name": "Relay A",
			},
		},
	} {
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}
	}

	logsDir := t.TempDir()
	store, err := openRequestLogStore(logsDir)
	if err != nil {
		t.Fatalf("open request log store: %v", err)
	}
	now := time.Now()
	for i := 0; i < 9; i++ {
		success := 1
		status := http.StatusOK
		if i == 8 {
			success = 0
			status = http.StatusBadGateway
		}
		id := fmt.Sprintf("ambiguous-history-%02d", i)
		_, err = store.db.ExecContext(context.Background(), `INSERT INTO request_log_entries (id, name, raw_log_path, size, modified, timestamp_text, timestamp_unix, provider, provider_name, auth_id, upstream_url, status, success, has_error, model, error_preview, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, id+".log", id+".log", 1, now.Unix(), now.Format(time.RFC3339Nano), now.Unix(), "claude", "Old Relay Name", "historical-auth", "https://relay.example/v1/messages", status, success, boolInt(success == 0), "claude-history", "fixture failure", now.Unix(), now.Unix())
		if err != nil {
			t.Fatalf("insert historical request %d: %v", i, err)
		}
	}
	if err := store.close(); err != nil {
		t.Fatalf("close request log store: %v", err)
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{RequestLogRetentionDays: 7}, manager)
	h.SetLogDirectory(logsDir)
	attachTestRequestLogSnapshot(t, h, logsDir)

	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/api-key-usage", nil)
	h.GetAPIKeyUsage(ginCtx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	var payload map[string]map[string]apiKeyUsageEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	bucket := payload["relay a"]
	if entry := bucket["https://relay.example/v1|first-key"]; entry.Success != 0 || entry.Failed != 0 {
		t.Fatalf("first key received ambiguous history: %#v", entry)
	}
	if entry := bucket["https://relay.example/v1|second-key"]; entry.Success != 0 || entry.Failed != 0 {
		t.Fatalf("second key received ambiguous history: %#v", entry)
	}
	unassigned := bucket["https://relay.example/v1|"]
	if unassigned.Success != 8 || unassigned.Failed != 1 {
		t.Fatalf("provider-level history = %d/%d, want 8/1; payload=%#v", unassigned.Success, unassigned.Failed, payload)
	}

	var total int64
	for _, entry := range bucket {
		total += entry.Success + entry.Failed
	}
	if total != 9 {
		t.Fatalf("provider history counted %d times, want 9", total)
	}
}
