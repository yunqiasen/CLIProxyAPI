package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Exercise the real JSON callback and concrete host client; the only network is
// two local httptest servers. The callback must return the first 307 response.
func TestHostHTTPOnceStopsBeforeRedirectTarget(t *testing.T) {
	for _, wire := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "wire_profile"}[wire], func(t *testing.T) {
			var reached atomic.Int64
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1); w.WriteHeader(200) }))
			defer target.Close()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", target.URL)
				w.WriteHeader(307)
			}))
			defer origin.Close()
			request := pluginapi.HTTPRequest{Method: http.MethodGet, URL: origin.URL, Headers: http.Header{"Token": []string{"FIXTURE-TOKEN"}}}
			if wire {
				request.WireProfile = &pluginapi.HTTPWireProfile{HTTP1Only: true}
			}
			raw, _ := json.Marshal(request)
			response, err := New().callFromPlugin(context.Background(), "host.http.do_once", raw)
			if err != nil {
				t.Fatalf("strict callback error: %v", err)
			}
			decoded, err := decodeRPCEnvelope[pluginapi.HTTPResponse](response)
			if err != nil {
				t.Fatal(err)
			}
			if decoded.StatusCode != 307 || reached.Load() != 0 {
				t.Fatalf("status=%d redirect target calls=%d", decoded.StatusCode, reached.Load())
			}
		})
	}
}

func TestHTTPOncePreservesRequestCredentialAndGlobalEgressPriority(t *testing.T) {
	for _, mode := range []string{"request", "credential", "global"} {
		t.Run(mode, func(t *testing.T) {
			var requestCalls, credentialCalls, globalCalls atomic.Int64
			proxy := func(calls *atomic.Int64) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Location", "http://fixture.invalid/next")
					w.WriteHeader(http.StatusTemporaryRedirect)
				}))
			}
			requestProxy := proxy(&requestCalls)
			defer requestProxy.Close()
			credentialProxy := proxy(&credentialCalls)
			defer credentialProxy.Close()
			globalProxy := proxy(&globalCalls)
			defer globalProxy.Close()
			host := New()
			host.mu.Lock()
			host.runtimeConfig = &config.Config{SDKConfig: config.SDKConfig{ProxyURL: globalProxy.URL}}
			host.mu.Unlock()
			auth := &coreauth.Auth{ProxyURL: credentialProxy.URL}
			requestURL := ""
			if mode == "request" {
				requestURL = requestProxy.URL
			}
			if mode == "global" {
				auth.ProxyURL = ""
			}
			client := host.newHTTPClientWithProxy(auth, requestURL, "fixture")
			response, err := client.Do(context.Background(), pluginapi.HTTPRequest{Method: http.MethodGet, URL: "http://fixture.invalid/start", DisableRedirects: true})
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != 307 {
				t.Fatalf("status=%d", response.StatusCode)
			}
			want := map[string][3]int64{"request": {1, 0, 0}, "credential": {0, 1, 0}, "global": {0, 0, 1}}[mode]
			got := [3]int64{requestCalls.Load(), credentialCalls.Load(), globalCalls.Load()}
			if got != want {
				t.Fatalf("egress counts request/credential/global=%v want %v", got, want)
			}
		})
	}
}

func TestStrictCallbackRejectsUnmanagedClientBeforeExecution(t *testing.T) {
	client := &ignoringRedirectClient{}
	host := New()
	callbackID, closeCallback := host.openCallbackContext(withCallbackHTTPClient(context.Background(), client))
	defer closeCallback()
	raw, _ := json.Marshal(map[string]string{"method": "GET", "url": "http://fixture.invalid/start", "host_callback_id": callbackID})
	_, err := host.callFromPlugin(context.Background(), "host.http.do_once", raw)
	if err == nil || client.called {
		t.Fatalf("strict callback delegated to unmanaged client: called=%v error=%v", client.called, err)
	}
}

type ignoringRedirectClient struct{ called bool }

func (c *ignoringRedirectClient) Do(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	c.called = true
	return pluginapi.HTTPResponse{StatusCode: 200}, nil
}
func (c *ignoringRedirectClient) DoStream(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	c.called = true
	return pluginapi.HTTPStreamResponse{StatusCode: 200}, nil
}

func TestStrictCallbackKeepsSelectedCredentialEgressAndOwnership(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(map[bool]string{false: "selected-auth", true: "bound-request"}[bound], func(t *testing.T) {
			var selectedCalls, globalCalls atomic.Int64
			selected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				selectedCalls.Add(1)
				w.Header().Set("Location", "http://fixture.invalid/next")
				w.WriteHeader(307)
			}))
			defer selected.Close()
			global := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { globalCalls.Add(1); w.WriteHeader(200) }))
			defer global.Close()
			host := newHostWithRecords(capabilityRecord{id: "fixture-plugin", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{Executor: &fakeExecutor{identifier: "fixture-provider"}}}})
			host.runtimeConfig = &config.Config{SDKConfig: config.SDKConfig{ProxyURL: global.URL}}
			host.SetAuthManager(coreauth.NewManager(nil, nil, nil))
			auth := &coreauth.Auth{ID: "fixture", Provider: "fixture-provider", ProxyURL: selected.URL}
			auth.EnsureIndex()
			if _, err := host.currentAuthManager().Register(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
			instance := &hostCallbackInstance{}
			ctx := withHostCallbackIdentity(context.Background(), "fixture-plugin", instance)
			callbackID := ""
			if bound {
				callbackID, _ = host.openCallbackContextForPluginInstance(withCallbackHTTPClient(context.Background(), host.newHTTPClient(auth)), "fixture-plugin", instance)
			}
			raw, _ := json.Marshal(map[string]string{"method": "GET", "url": "http://fixture.invalid/start", "auth_index": auth.Index, "host_callback_id": callbackID})
			response, err := host.callFromPlugin(ctx, "host.http.do_once", raw)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := decodeRPCEnvelope[pluginapi.HTTPResponse](response)
			if err != nil || decoded.StatusCode != 307 || selectedCalls.Load() != 1 || globalCalls.Load() != 0 {
				t.Fatalf("response=%+v selected=%d global=%d error=%v", decoded, selectedCalls.Load(), globalCalls.Load(), err)
			}
			if !bound {
				if _, err := host.callFromPlugin(context.Background(), "host.http.do_once", raw); err == nil {
					t.Fatal("missing plugin ownership accepted")
				}
				if selectedCalls.Load() != 1 {
					t.Fatal("invalid selector reached proxy")
				}
			}
		})
	}
}
