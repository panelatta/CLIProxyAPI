package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accesspolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func newUpstreamTestServer(t *testing.T) *Server {
	t.Helper()
	return newTestServerWithConfig(t, &config.Config{
		SDKConfig: config.SDKConfig{APIKeys: []string{"plain", "bound", "multi"}, APIKeyEntries: []config.AccessAPIKeyEntry{
			{APIKey: "plain"}, {APIKey: "bound", AllowedUpstreams: []string{"ds"}}, {APIKey: "multi", AllowedUpstreams: []string{"default", "ds"}},
		}},
		ClaudeKey: []config.ClaudeKey{{APIKey: "up", BaseURL: "https://ds.example", UpstreamID: "ds"}},
	})
}

func serveUpstream(server *Server, method, target, key string, header http.Header) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, strings.NewReader(`{"model":"no-such-model","messages":[]}`))
	request.Header = header.Clone()
	if request.Header == nil {
		request.Header = make(http.Header)
	}
	request.Header.Set("Content-Type", "application/json")
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	recorder := httptest.NewRecorder()
	server.server.Handler.ServeHTTP(recorder, request)
	return recorder
}

func TestUpstreamRouteAccess(t *testing.T) {
	server := newUpstreamTestServer(t)
	for _, tt := range []struct {
		method, target, key string
		status              int
		code                string
	}{
		{http.MethodPost, "/u/ds/v1/messages?beta=true", "bound", http.StatusBadRequest, "unknown provider for model"},
		{http.MethodPost, "/u/DS/v1/messages", "multi", http.StatusBadRequest, "unknown provider for model"},
		{http.MethodPost, "/u/default/v1/messages", "plain", http.StatusBadRequest, "unknown provider for model"},
		{http.MethodPost, "/u/ds/v1/messages", "plain", http.StatusForbidden, "upstream_not_allowed"},
		{http.MethodPost, "/u/default/v1/messages", "bound", http.StatusForbidden, "upstream_not_allowed"},
		{http.MethodPost, "/u/unknown/v1/messages", "bound", http.StatusForbidden, "upstream_not_allowed"},
		{http.MethodPost, "/u/ds/v1/messages", "wrong", http.StatusUnauthorized, ""},
		{http.MethodPost, "/v1/images/generations", "bound", http.StatusForbidden, "product_not_allowed"},
		{http.MethodGet, "/u/ds/v1/models", "bound", http.StatusOK, ""},
		{http.MethodGet, "/u/ds/v1/models/vendor/hidden", "bound", http.StatusNotFound, ""},
	} {
		recorder := serveUpstream(server, tt.method, tt.target, tt.key, nil)
		body := recorder.Body.String()
		if recorder.Code != tt.status || tt.code != "" && !strings.Contains(body, tt.code) {
			t.Errorf("%s %s with %q = %d %s, want %d %s", tt.method, tt.target, tt.key, recorder.Code, body, tt.status, tt.code)
		}
	}
	forbidden := serveUpstream(server, http.MethodPost, "/u/default/v1/messages", "bound", nil).Body.String()
	unknown := serveUpstream(server, http.MethodPost, "/u/unknown/v1/messages", "bound", nil).Body.String()
	if forbidden != unknown {
		t.Errorf("a denial reveals which upstreams exist: %s / %s", forbidden, unknown)
	}
}

func TestUpstreamRouteForwardsOnlySupportedPaths(t *testing.T) {
	var got []string
	handler := upstreamRouteHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.String()+" "+accesspolicy.Route(r.Context()))
	}))
	serve := func(method, target string, header http.Header) int {
		request := httptest.NewRequest(method, target, nil)
		request.Header = header
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	for target, want := range map[string]string{
		"/u/ds/v1/messages?beta=true":  "POST /v1/messages?beta=true ds",
		"/v1/messages":                 "POST /v1/messages ",
		"/v0/management/config":        "POST /v0/management/config ",
		"/u/ds/v1/responses?key=a%2Fb": "POST /v1/responses?key=a%2Fb ds",
	} {
		got = nil
		if serve(http.MethodPost, target, nil); len(got) != 1 || got[0] != want {
			t.Errorf("%s forwarded as %q, want %q", target, got, want)
		}
	}
	got = nil
	for _, target := range []string{
		"/u/ds/v0/management/config", "/u/ds/v8/management/config", "/u/ds/v1/files", "/u/ds/v1/messages/", "/u/ds//v1/messages",
		"/u/ds/v1/Messages", "/u//v1/messages", "/u/ds", "/u/", "/u/ds/../v0/management/config", "/u/ds/v1/models/../files",
		"/u/ds%2F..%2Fv0/management/config", "/u/a.b/v1/messages", "/u/ds/u/ds/v1/messages",
	} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			if code := serve(method, target, nil); code != http.StatusNotFound || len(got) != 0 {
				t.Errorf("%s %s = %d, forwarded %q", method, target, code, got)
				got = nil
			}
		}
	}
	preflight := http.Header{"Access-Control-Request-Method": {http.MethodPost}}
	if serve(http.MethodOptions, "/u/ds/v1/messages", preflight); len(got) != 1 {
		t.Error("CORS preflight was not forwarded")
	}
	got = nil
	if serve(http.MethodOptions, "/u/ds/v0/management/config", preflight); len(got) != 0 {
		t.Error("CORS preflight reached an unsupported path")
	}
}

func TestUpstreamRouteReachesExecutionContext(t *testing.T) {
	server := newUpstreamTestServer(t)
	server.engine.POST("/v1/some-new-endpoint", func(c *gin.Context) {
		// Handlers build execution contexts from the background context this way.
		c.JSON(http.StatusOK, gin.H{"route": accesspolicy.Route(context.WithValue(context.Background(), "gin", c))})
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/some-new-endpoint", nil)
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, request.WithContext(accesspolicy.WithRoute(request.Context(), "ds")))
	if route := ojson.GetBytes(recorder.Body.Bytes(), "route").String(); route != "ds" {
		t.Fatalf("route = %q, status = %d", route, recorder.Code)
	}
	forged := serveUpstream(server, http.MethodPost, "/v1/some-new-endpoint", "", http.Header{"Upstreamroute": {"ds"}, "X-Upstream-Id": {"ds"}})
	if route := ojson.GetBytes(forged.Body.Bytes(), "route").String(); route != "" {
		t.Errorf("a header selected the upstream %q", route)
	}
}
