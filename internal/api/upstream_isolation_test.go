package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	upstreamTestModel   = "claude-sonnet-4-6"
	upstreamForcedModel = "claude-opus-4-6"
)

// upstreamMarkerExecutor answers with the base URL of the credential it was given.
type upstreamMarkerExecutor struct {
	served sync.Map // "<upstream> <model>" of every attempt
	fail   atomic.Value
}

func (e *upstreamMarkerExecutor) Identifier() string { return "claude" }

func (e *upstreamMarkerExecutor) serve(a *auth.Auth, model string) (string, error) {
	marker := "oauth"
	if a.Attributes["base_url"] != "" {
		marker = strings.TrimSuffix(strings.TrimPrefix(a.Attributes["base_url"], "https://"), ".example")
	}
	e.served.Store(marker+" "+model, true)
	if failing, _ := e.fail.Load().(string); failing == marker {
		return "", &auth.Error{Code: "upstream_down", Message: marker + " is down", HTTPStatus: http.StatusInternalServerError}
	}
	return marker, nil
}

func (e *upstreamMarkerExecutor) take() string {
	var out []string
	e.served.Range(func(marker, _ any) bool {
		out = append(out, marker.(string))
		e.served.Delete(marker)
		return true
	})
	return strings.Join(out, "+")
}

func (e *upstreamMarkerExecutor) Execute(_ context.Context, a *auth.Auth, request coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	marker, err := e.serve(a, request.Model)
	return coreexecutor.Response{Payload: []byte(fmt.Sprintf(`{"served_by":%q}`, marker))}, err
}

func (e *upstreamMarkerExecutor) CountTokens(_ context.Context, a *auth.Auth, request coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	_, err := e.serve(a, request.Model)
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":1}`)}, err
}

func (e *upstreamMarkerExecutor) ExecuteStream(_ context.Context, a *auth.Auth, request coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	marker, err := e.serve(a, request.Model)
	if err != nil {
		return nil, err
	}
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"" + marker + "\"}}\n\n")}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *upstreamMarkerExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) {
	return a, nil
}

func (e *upstreamMarkerExecutor) HttpRequest(context.Context, *auth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type upstreamHarness struct {
	*testing.T
	server   *Server
	manager  *auth.Manager
	executor *upstreamMarkerExecutor
	known    map[string]bool
}

func upstreamYAML(oneID, twoID, boundTo string) string {
	return fmt.Sprintf(`config-version: 8
access:
  api-keys:
    - {api-key: plain}
    - {api-key: bound, allowed-upstreams: [%s]}
    - {api-key: multi, allowed-upstreams: [default, one, two]}
    - {api-key: forced, allowed-upstreams: [two], force-model: %s}
api-keys:
  claude:
    - {name: one, upstream-id: %s, base-url: "https://one.example", models: [{name: m, alias: %[5]s}, {name: n, alias: %[2]s}], keys: [{api-key: up-1}]}
    - {name: two, upstream-id: %[4]s, base-url: "https://two.example", models: [{name: m, alias: %[5]s}, {name: n, alias: %[2]s}], keys: [{api-key: up-2}]}
`, boundTo, upstreamForcedModel, oneID, twoID, upstreamTestModel)
}

func newUpstreamHarness(t *testing.T, text string) *upstreamHarness {
	t.Helper()
	cfg, err := config.ParseConfigBytes([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	server := newTestServerWithConfig(t, cfg)
	h := &upstreamHarness{T: t, server: server, manager: server.handlers.AuthManager, executor: &upstreamMarkerExecutor{}, known: make(map[string]bool)}
	h.manager.RegisterExecutor(h.executor)
	h.apply(&auth.Auth{ID: t.Name() + "-oauth", Provider: "claude", Status: auth.StatusActive, FileName: "claude.json"})
	h.applyConfig(cfg)
	h.applyCredentials(cfg)
	return h
}

func (h *upstreamHarness) parse(text string) *config.Config {
	h.Helper()
	cfg, err := config.ParseConfigBytes([]byte(text))
	if err != nil {
		h.Fatal(err)
	}
	return cfg
}

// applyConfig and applyCredentials are the two steps of a reload, in the order the
// watcher runs them.
func (h *upstreamHarness) applyConfig(cfg *config.Config) {
	h.manager.SetConfig(cfg)
	h.server.UpdateClients(cfg)
}

func (h *upstreamHarness) applyCredentials(cfg *config.Config) {
	h.Helper()
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()})
	if err != nil {
		h.Fatal(err)
	}
	for _, a := range auths {
		h.apply(a)
	}
}

func (h *upstreamHarness) apply(a *auth.Auth) {
	h.Helper()
	update := h.manager.Register
	if h.known[a.ID] {
		update = h.manager.Update
	}
	if _, err := update(context.Background(), a); err != nil {
		h.Fatal(err)
	}
	if !h.known[a.ID] {
		h.known[a.ID] = true
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: upstreamTestModel}, {ID: upstreamForcedModel}})
		h.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	}
	h.manager.RefreshSchedulerEntry(a.ID)
}

func (h *upstreamHarness) send(path, key, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	h.server.server.Handler.ServeHTTP(recorder, request)
	return recorder
}

func (h *upstreamHarness) post(path, key, body string) int {
	return h.send(path, key, body).Code
}

// attemptOn is what the executor records: groups map the requested model to "m" and
// the forced one to "n", while the OAuth credential gets the model unchanged.
func attemptOn(upstream string, forced bool) string {
	switch {
	case upstream == "oauth":
		return upstream + " " + upstreamTestModel
	case forced:
		return upstream + " n"
	default:
		return upstream + " m"
	}
}

func upstreamBody(path string, stream bool) string {
	content := `"messages":[{"role":"user","content":"x"}]`
	if strings.HasSuffix(path, "/responses") {
		content = `"input":"x"`
	}
	return fmt.Sprintf(`{"model":%q,"max_tokens":8,"stream":%t,%s}`, upstreamTestModel, stream, content)
}

func TestUpstreamIsolationEndToEnd(t *testing.T) {
	h := newUpstreamHarness(t, upstreamYAML("one", "two", "one"))
	for _, tt := range []struct{ prefix, key, want string }{
		{"", "plain", "oauth"}, {"/u/default", "plain", "oauth"},
		{"", "bound", "one"}, {"/u/one", "bound", "one"},
		{"", "multi", "oauth"}, {"/u/one", "multi", "one"}, {"/u/two", "multi", "two"},
		{"", "forced", "two"}, {"/u/two", "forced", "two"},
	} {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions", "/v1/responses"} {
			for _, stream := range []bool{false, true} {
				if stream && strings.HasSuffix(path, "count_tokens") {
					continue
				}
				for range 4 {
					if code := h.post(tt.prefix+path, tt.key, upstreamBody(path, stream)); code != http.StatusOK {
						t.Errorf("%s%s stream=%v with %q = %d", tt.prefix, path, stream, tt.key, code)
					}
				}
				want := attemptOn(tt.want, tt.key == "forced")
				if got := h.executor.take(); got != want {
					t.Errorf("%s%s stream=%v with %q was served by %q, want %q", tt.prefix, path, stream, tt.key, got, want)
				}
			}
		}
	}
	for _, denied := range []struct{ path, key string }{{"/u/one/v1/messages", "plain"}, {"/u/two/v1/messages", "bound"}, {"/u/default/v1/messages", "bound"}} {
		if code := h.post(denied.path, denied.key, upstreamBody(denied.path, false)); code != http.StatusForbidden {
			t.Errorf("%s with %q = %d", denied.path, denied.key, code)
		}
	}
	if got := h.executor.take(); got != "" {
		t.Errorf("a denied request was served by %q", got)
	}
}

func TestUpstreamIsolationDoesNotFailOver(t *testing.T) {
	for key, upstream := range map[string]string{"plain": "oauth", "bound": "one"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%v", key, stream), func(t *testing.T) {
				h := newUpstreamHarness(t, upstreamYAML("one", "two", "one"))
				h.executor.fail.Store(upstream)
				for range 3 {
					if code := h.post("/v1/messages", key, upstreamBody("/v1/messages", stream)); code < http.StatusInternalServerError {
						t.Errorf("status = %d while %s is down", code, upstream)
					}
				}
				if got := h.executor.take(); got != attemptOn(upstream, false) {
					t.Errorf("used %q while %s is down", got, upstream)
				}
			})
		}
	}
}

func TestUpstreamIsolationReload(t *testing.T) {
	initial, swapped := upstreamYAML("one", "two", "one"), upstreamYAML("two", "one", "one")
	h := newUpstreamHarness(t, initial)
	served := func(key string) string {
		h.executor.take()
		for range 4 {
			h.post("/v1/messages", key, upstreamBody("/v1/messages", false))
		}
		return h.executor.take()
	}
	next := h.parse(swapped)
	h.applyConfig(next)
	if got := served("plain"); got != attemptOn("oauth", false) {
		t.Errorf("between the reload steps the plain key used %q", got)
	}
	h.applyCredentials(next)
	for key, want := range map[string]string{"plain": "oauth", "bound": "two", "forced": "one"} {
		if got := served(key); got != attemptOn(want, key == "forced") {
			t.Errorf("after the reload %q used %q, want %q", key, got, want)
		}
	}

	// The shared pool must never receive an isolated credential, nor the reverse,
	// at any point of repeated reloads.
	stop := make(chan struct{})
	var clients, ready sync.WaitGroup
	counts := map[string]*atomic.Int64{"plain": new(atomic.Int64), "bound": new(atomic.Int64)}
	var crossed atomic.Value
	for key, count := range counts {
		ready.Add(1)
		clients.Go(func() {
			for started := false; ; {
				recorder := h.send("/v1/messages", key, upstreamBody("/v1/messages", false))
				if recorder.Code == http.StatusOK {
					count.Add(1)
					if strings.Contains(recorder.Body.String(), "oauth") != (key == "plain") {
						crossed.Store(key + ": " + recorder.Body.String())
					}
				}
				if !started {
					started = true
					ready.Done()
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	ready.Wait()
	before := map[string]int64{"plain": counts["plain"].Load(), "bound": counts["bound"].Load()}
	for i := range 40 {
		cfg := h.parse([]string{initial, swapped}[i%2])
		h.applyConfig(cfg)
		h.applyCredentials(cfg)
	}
	for key, count := range counts {
		if count.Load() == before[key] {
			t.Errorf("no %q request was served during the reloads", key)
		}
	}
	close(stop)
	clients.Wait()
	if got := crossed.Load(); got != nil {
		t.Errorf("a request crossed pools during a reload: %v", got)
	}
	for key, want := range map[string]string{"plain": "oauth", "bound": "two", "forced": "one"} {
		if got := served(key); got != attemptOn(want, key == "forced") {
			t.Errorf("after all reloads %q used %q, want %q", key, got, want)
		}
	}
}
