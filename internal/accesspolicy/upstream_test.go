package accesspolicy

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func upstreamConfig() *config.SDKConfig {
	return &config.SDKConfig{
		APIKeys: []string{"plain", "bound", "multi", "none"},
		APIKeyEntries: []config.AccessAPIKeyEntry{
			{APIKey: "plain"}, {APIKey: "bound", AllowedUpstreams: []string{"ds"}},
			{APIKey: "multi", AllowedUpstreams: []string{"default", "ds"}}, {APIKey: "none", AllowedUpstreams: []string{}},
		},
	}
}

func TestPolicyUpstream(t *testing.T) {
	cfg := upstreamConfig()
	for _, tt := range []struct {
		key, route, want string
		ok               bool
	}{
		{"plain", "", "default", true}, {"plain", "default", "default", true}, {"plain", "ds", "", false},
		{"bound", "", "ds", true}, {"bound", "ds", "ds", true}, {"bound", "default", "", false}, {"bound", "nope", "", false},
		{"multi", "", "default", true}, {"multi", "ds", "ds", true},
		{"none", "", "", false}, {"none", "default", "", false}, {"none", "__deny_all__", "", false},
		{"unknown", "", "default", true}, {"unknown", "ds", "", false}, {"", "ds", "", false},
	} {
		ctx := WithRoute(WithPrincipal(context.Background(), tt.key, false), tt.route)
		got, ok := ForRequest(cfg, ctx).Upstream()
		if ok != tt.ok || ok && got != tt.want {
			t.Errorf("key %q route %q = %q, %v; want %q, %v", tt.key, tt.route, got, ok, tt.want, tt.ok)
		}
	}
	if !ForKey(cfg, "bound").Restricted() || ForKey(cfg, "multi").Restricted() || !ForKey(cfg, "multi").WithRoute("ds").Restricted() {
		t.Error("only requests for an isolated upstream are restricted")
	}
	var denied DeniedError
	if _, err := ForKey(cfg, "none").Filter([]string{"claude"}); !errors.As(err, &denied) || !denied.Upstream {
		t.Errorf("Filter error = %v", err)
	}
}

func TestRemovedBoundKeyIsDenied(t *testing.T) {
	cfg := upstreamConfig()
	cfg.APIKeys, cfg.APIKeyEntries = nil, nil
	ctx := WithPrincipal(context.Background(), "bound", true)
	if _, err := ForRequest(cfg, ctx).Filter([]string{"claude"}); err == nil {
		t.Fatal("a removed bound key fell back to the shared pool")
	}
}

func TestPolicyAllowsRequest(t *testing.T) {
	cfg := upstreamConfig()
	for _, tt := range []struct {
		method, path string
		open         bool
	}{
		{http.MethodPost, "/v1/messages", true}, {http.MethodPost, "/v1/messages/count_tokens", true},
		{http.MethodPost, "/v1/chat/completions", true}, {http.MethodPost, "/v1/responses", true},
		{http.MethodGet, "/v1/models", true}, {http.MethodGet, "/v1/models/vendor/model", true},
		{http.MethodGet, "/v1/responses", false}, {http.MethodGet, "/v1/messages", false}, {http.MethodDelete, "/v1/models/x", false},
		{http.MethodPost, "/v1/responses/compact", false}, {http.MethodPost, "/v1/images/generations", false},
		{http.MethodPost, "/v1beta/models/x:generateContent", false}, {http.MethodGet, "/v1/models/", false},
		{http.MethodGet, "/v1/models/../files", false}, {http.MethodPost, "/v1/some-new-endpoint", false},
	} {
		if got := ForKey(cfg, "bound").AllowsRequest(tt.method, tt.path) == nil; got != tt.open {
			t.Errorf("isolated %s %s open = %v", tt.method, tt.path, got)
		}
		if err := ForKey(cfg, "multi").AllowsRequest(tt.method, tt.path); err != nil {
			t.Errorf("shared %s %s: %v", tt.method, tt.path, err)
		}
	}
	var denied DeniedError
	if err := ForKey(cfg, "none").AllowsRequest(http.MethodPost, "/v1/messages"); !errors.As(err, &denied) || !denied.Upstream {
		t.Errorf("key without upstreams: %v", err)
	}
}
