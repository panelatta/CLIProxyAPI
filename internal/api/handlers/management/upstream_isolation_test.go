package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Existing /v0 clients replace whole lists without knowing the isolation fields.
func TestLegacyWritesKeepUpstreamIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const raw = `config-version: 8
access: {api-keys: [{api-key: plain}, {api-key: bound, allowed-upstreams: [ds]}]}
api-keys:
  claude:
    - {name: shared, upstream-id: default, base-url: "https://shared.example", keys: [{api-key: up-0}]}
    - {name: ds, upstream-id: ds, base-url: "https://ds.example", keys: [{api-key: up-1}]}
  openai-compatibility:
    - {name: compat, upstream-id: compat, base-url: "https://compat.example/v1", keys: [{api-key: up-2}]}
`
	for _, tt := range []struct {
		name, method, body string
		handler            func(*Handler) gin.HandlerFunc
		wantClaude         string
	}{
		{"claude groups", http.MethodPut, `[{"api-key":"up-0","base-url":"https://shared.example"},{"api-key":"up-1","base-url":"https://ds.example"}]`,
			func(h *Handler) gin.HandlerFunc { return h.PutClaudeKeys }, "ds"},
		{"rotated key", http.MethodPut, `[{"api-key":"up-0","base-url":"https://shared.example"},{"api-key":"rotated","base-url":"https://ds.example"}]`,
			func(h *Handler) gin.HandlerFunc { return h.PutClaudeKeys }, "ds"},
		{"changed id", http.MethodPut, `[{"api-key":"up-0","base-url":"https://shared.example"},{"api-key":"up-1","base-url":"https://ds.example","upstream-id":"other"}]`,
			func(h *Handler) gin.HandlerFunc { return h.PutClaudeKeys }, "other"},
		{"compat groups", http.MethodPut, `[{"name":"compat","base-url":"https://compat.example/v1","api-key-entries":[{"api-key":"up-9"}]}]`,
			func(h *Handler) gin.HandlerFunc { return h.PutOpenAICompat }, "ds"},
		{"key entries", http.MethodPut, `[{"api-key":"plain"},{"api-key":"bound","name":"renamed"}]`,
			func(h *Handler) gin.HandlerFunc { return h.PutAPIKeyEntries }, "ds"},
		{"patched group", http.MethodPatch, `{"index":1,"value":{"priority":3,"base-url":"https://ds.example"}}`,
			func(h *Handler) gin.HandlerFunc { return h.PatchClaudeKey }, "ds"},
		{"patched entry", http.MethodPatch, `{"index":1,"value":{"api-key":"bound","name":"renamed"}}`,
			func(h *Handler) gin.HandlerFunc { return h.PatchAPIKeyEntries }, "ds"},
		{"plain keys", http.MethodPut, `["plain","bound"]`, func(h *Handler) gin.HandlerFunc { return h.PutAPIKeys }, "ds"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: cfg, configFilePath: path}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(tt.method, "/", strings.NewReader(tt.body))
			tt.handler(h)(c)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
			}
			saved, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			for name, got := range map[string]*config.Config{"memory": h.cfg, "file": saved} {
				if tt.name == "patched group" && (len(got.ClaudeKey) != 2 || got.ClaudeKey[1].Priority != 3) {
					t.Errorf("%s: the group edit was lost: %+v", name, got.ClaudeKey)
				}
				if (tt.name == "patched entry" || tt.name == "key entries") && got.APIKeyEntries[1].Name != "renamed" {
					t.Errorf("%s: the key edit was lost: %+v", name, got.APIKeyEntries)
				}
				if len(got.ClaudeKey) != 2 || got.ClaudeKey[0].UpstreamID != "default" || got.ClaudeKey[1].UpstreamID != tt.wantClaude {
					t.Errorf("%s: claude groups = %+v", name, got.ClaudeKey)
				}
				if len(got.OpenAICompatibility) != 1 || got.OpenAICompatibility[0].UpstreamID != "compat" {
					t.Errorf("%s: compat groups = %+v", name, got.OpenAICompatibility)
				}
				if upstreams := got.AllowedUpstreamsForKey("bound"); !slices.Equal(upstreams, []string{"ds"}) {
					t.Errorf("%s: bound key upstreams = %v", name, upstreams)
				}
				if upstreams := got.AllowedUpstreamsForKey("plain"); !slices.Equal(upstreams, []string{config.DefaultUpstreamID}) {
					t.Errorf("%s: plain key upstreams = %v", name, upstreams)
				}
			}
		})
	}
}

func TestConfigV8ClearsUpstreamIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	const raw = `config-version: 8
access: {api-keys: [{api-key: bound, allowed-upstreams: [ds]}]}
api-keys: {claude: [{name: ds, upstream-id: ds, base-url: "https://ds.example", keys: [{api-key: up-1}]}]}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	for target, body := range map[string]string{
		"access/api-keys": `[{"api-key":"bound"}]`,
		"api-keys/claude": `[{"name":"ds","base-url":"https://ds.example","keys":[{"api-key":"up-1"}]}]`,
	} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/v8/management/config/"+target, strings.NewReader(body)))
		if recorder.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d: %s", target, recorder.Code, recorder.Body.String())
		}
	}
	saved, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.ClaudeKey) != 1 || saved.ClaudeKey[0].UpstreamID != "" || saved.APIKeyEntries[0].AllowedUpstreams != nil || saved.UpstreamIsolation().Enabled() {
		t.Errorf("isolation was not cleared: %+v %+v", saved.ClaudeKey, saved.APIKeyEntries)
	}
}
