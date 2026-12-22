package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accesspolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const isolationModel = "shared-isolation-alias"

type isolationExecutor struct{ *forceMappingExecutor }

func (isolationExecutor) CountTokens(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func isolationTestConfig() *config.Config {
	return &config.Config{
		SDKConfig: config.SDKConfig{APIKeys: []string{"plain", "bound", "multi", "none"}, APIKeyEntries: []config.AccessAPIKeyEntry{
			{APIKey: "plain"}, {APIKey: "bound", AllowedUpstreams: []string{"ds"}},
			{APIKey: "multi", AllowedUpstreams: []string{"default", "ds"}}, {APIKey: "none", AllowedUpstreams: []string{}},
		}},
		ClaudeKey: []config.ClaudeKey{{APIKey: "a", BaseURL: "https://ds.example", UpstreamID: "ds"}, {APIKey: "b", BaseURL: "https://other.example"}},
	}
}

func newIsolationManager(t *testing.T, cfg *config.Config) (*Manager, map[string]*Auth) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(isolationExecutor{&forceMappingExecutor{id: "claude"}})
	auths := make(map[string]*Auth)
	for name, attributes := range map[string]map[string]string{
		"oauth": {AttributeUpstreamID: "ds"}, // Not a configured credential, so the ID is ignored.
		"ds":    {AttributeSourceBackend: "config", AttributeSource: "config:claude[a]", AttributeAPIKey: "a", AttributeUpstreamID: "ds"},
		"none":  {AttributeSourceBackend: "config", AttributeSource: "config:claude[b]", AttributeAPIKey: "b"},
	} {
		a, err := manager.Register(context.Background(), &Auth{ID: t.Name() + "-" + name, Provider: "claude", Status: StatusActive, Attributes: attributes})
		if err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: isolationModel}, {ID: "only-" + name}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
		manager.RefreshSchedulerEntry(a.ID)
		auths[name] = a
	}
	return manager, auths
}

func isolationContext(key, route string) context.Context {
	ctx := accesspolicy.WithPrincipal(context.Background(), key, false)
	if route != "" {
		ctx = accesspolicy.WithRoute(ctx, route)
	}
	return ctx
}

func assertUpstreamDenied(t *testing.T, err error) {
	t.Helper()
	var denied accesspolicy.DeniedError
	if !errors.As(err, &denied) || !denied.Upstream {
		t.Fatalf("expected an upstream denial, got %v", err)
	}
}

func TestUpstreamIsolationSelection(t *testing.T) {
	manager, auths := newIsolationManager(t, isolationTestConfig())
	request := executor.Request{Model: isolationModel}
	for _, tt := range []struct{ key, route, want string }{
		{"plain", "", "oauth"}, {"bound", "", "ds"}, {"multi", "", "oauth"}, {"multi", "ds", "ds"}, {"", "", "oauth"},
	} {
		ctx := isolationContext(tt.key, tt.route)
		for range 6 {
			for name, call := range map[string]func(executor.Options) error{
				"execute": func(o executor.Options) error {
					_, err := manager.Execute(ctx, []string{"claude"}, request, o)
					return err
				},
				"count": func(o executor.Options) error {
					_, err := manager.ExecuteCount(ctx, []string{"claude"}, request, o)
					return err
				},
				"stream": func(o executor.Options) error {
					stream, err := manager.ExecuteStream(ctx, []string{"claude"}, request, o)
					if err == nil {
						for range stream.Chunks {
						}
					}
					return err
				},
			} {
				var selected string
				if err := call(executor.Options{Metadata: map[string]any{executor.SelectedAuthCallbackMetadataKey: func(id string) { selected = id }}}); err != nil {
					t.Fatalf("%s %q%q: %v", name, tt.key, tt.route, err)
				}
				if selected != auths[tt.want].ID {
					t.Fatalf("%s key %q route %q used %q, want %q", name, tt.key, tt.route, selected, tt.want)
				}
			}
			selected, err := manager.SelectAuth(ctx, "claude", isolationModel, executor.Options{})
			if err != nil || selected.ID != auths[tt.want].ID {
				t.Fatalf("SelectAuth key %q route %q = %v, %v", tt.key, tt.route, selected, err)
			}
		}
	}
	for _, ctx := range []context.Context{isolationContext("none", ""), isolationContext("plain", "ds"), isolationContext("bound", "default"), isolationContext("", "ds")} {
		_, err := manager.Execute(ctx, []string{"claude"}, request, executor.Options{})
		assertUpstreamDenied(t, err)
	}
}

func TestUpstreamIsolationPinnedCredential(t *testing.T) {
	manager, auths := newIsolationManager(t, isolationTestConfig())
	for key, foreign := range map[string]string{"plain": "ds", "bound": "oauth"} {
		for _, id := range []string{foreign, "none"} {
			opts := executor.Options{Metadata: map[string]any{executor.PinnedAuthMetadataKey: auths[id].ID}}
			if _, err := manager.Execute(isolationContext(key, ""), []string{"claude"}, executor.Request{Model: isolationModel}, opts); err == nil {
				t.Errorf("key %q used the pinned credential %q", key, id)
			}
		}
	}
	if manager.HasAlternativeTargetForModel(isolationContext("bound", ""), []string{"claude"}, isolationModel, executor.Options{}, auths["ds"].ID) {
		t.Error("another upstream was offered as an alternative")
	}
}

func TestUpstreamIsolationHTTPRequests(t *testing.T) {
	manager, auths := newIsolationManager(t, isolationTestConfig())
	for _, tt := range []struct{ key, auth string }{{"plain", "ds"}, {"plain", "none"}, {"bound", "oauth"}, {"bound", "none"}} {
		ctx, credential := isolationContext(tt.key, ""), auths[tt.auth]
		request := httptest.NewRequest(http.MethodGet, "https://example.test", nil)
		assertUpstreamDenied(t, manager.PrepareHttpRequest(ctx, credential, request))
		_, err := manager.HttpRequest(ctx, credential, request)
		assertUpstreamDenied(t, err)
		_, err = manager.ResponsesHTTPRequest(ctx, credential, "resp_test", nil)
		assertUpstreamDenied(t, err)
	}
	if err := manager.PrepareHttpRequest(isolationContext("bound", ""), auths["ds"], httptest.NewRequest(http.MethodGet, "https://example.test", nil)); err != nil {
		var denied accesspolicy.DeniedError
		if errors.As(err, &denied) {
			t.Error("the key's own upstream was denied")
		}
	}
}

// The configuration is swapped before the credentials are updated. Until both are
// in place a request must be refused rather than served by the other pool.
func TestUpstreamIsolationReloadOrder(t *testing.T) {
	cfg := isolationTestConfig()
	cfg.ClaudeKey[0].UpstreamID, cfg.APIKeyEntries = "", nil
	manager, auths := newIsolationManager(t, cfg)
	request := executor.Request{Model: isolationModel}
	served := func(key string) map[string]bool {
		out := make(map[string]bool)
		for range 12 {
			opts := executor.Options{Metadata: map[string]any{executor.SelectedAuthCallbackMetadataKey: func(id string) { out[id] = true }}}
			_, _ = manager.Execute(isolationContext(key, ""), []string{"claude"}, request, opts)
		}
		return out
	}
	if got := served("plain"); !got[auths["none"].ID] {
		t.Fatalf("an unconfigured server must use every credential, got %v", got)
	}
	manager.SetConfig(isolationTestConfig())
	if got := served("plain"); len(got) != 1 || !got[auths["oauth"].ID] {
		t.Errorf("shared pool after enabling = %v", got)
	}
	renamed := isolationTestConfig()
	renamed.ClaudeKey[0].UpstreamID, renamed.APIKeyEntries[1].AllowedUpstreams = "new", []string{"new"}
	manager.SetConfig(renamed)
	if got := served("bound"); len(got) != 0 {
		t.Errorf("a stale credential served the renamed upstream: %v", got)
	}
}

func TestUpstreamScopeRequiresResolution(t *testing.T) {
	credential := &Auth{ID: "x", Provider: "claude"}
	if !upstreamScopeFromContext(context.Background()).allows(credential) {
		t.Error("internal work without a client must keep the shared pool")
	}
	if upstreamScopeFromContext(isolationContext("plain", "")).allows(credential) || upstreamScopeFromContext(isolationContext("", "ds")).allows(credential) {
		t.Error("a client request without a resolved scope must be refused")
	}
	manager, _ := newIsolationManager(t, isolationTestConfig())
	assertUpstreamDenied(t, authorizeHomeUpstream(manager.withUpstreamScope(isolationContext("bound", ""))))
	if err := authorizeHomeUpstream(manager.withUpstreamScope(isolationContext("plain", ""))); err != nil {
		t.Error(err)
	}
}

func TestUpstreamModelFilter(t *testing.T) {
	manager, _ := newIsolationManager(t, isolationTestConfig())
	for _, tt := range []struct {
		key, route, model string
		want              bool
	}{
		{"plain", "", isolationModel, true}, {"bound", "", isolationModel, true},
		{"plain", "", "only-oauth", true}, {"plain", "", "only-ds", false}, {"plain", "", "only-none", false},
		{"bound", "", "only-ds", true}, {"bound", "", "only-oauth", false}, {"multi", "ds", "only-ds", true},
		{"plain", "", "no-local-credential", true}, {"bound", "", "no-local-credential", false},
	} {
		if got := manager.UpstreamModelFilter(isolationContext(tt.key, tt.route))(tt.model); got != tt.want {
			t.Errorf("key %q route %q model %q = %v", tt.key, tt.route, tt.model, got)
		}
	}
	if manager.UpstreamModelFilter(isolationContext("none", "")) != nil || NewManager(nil, nil, nil).UpstreamModelFilter(isolationContext("plain", "")) != nil {
		t.Error("denied requests and unconfigured servers must not filter models")
	}
}
