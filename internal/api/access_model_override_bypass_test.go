package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
	codexlive "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/live"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	forceTestKey       = "forced-key"
	forceTestPlainKey  = "plain-key"
	forceTestModel     = "force-test-cheap"
	forceTestRequested = "force-test-expensive"
)

type forceModelExecution struct {
	model   string
	payload []byte
}

// forceModelCaptureExecutor records what would have been sent upstream.
type forceModelCaptureExecutor struct {
	mu    sync.Mutex
	calls []forceModelExecution
}

func (e *forceModelCaptureExecutor) record(req coreexecutor.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, forceModelExecution{model: req.Model, payload: bytes.Clone(req.Payload)})
}

func (e *forceModelCaptureExecutor) take() []forceModelExecution {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}

func (e *forceModelCaptureExecutor) Identifier() string { return "codex" }

func (e *forceModelCaptureExecutor) Execute(_ context.Context, _ *auth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req)
	return coreexecutor.Response{Payload: []byte(`{"id":"resp-1"}`)}, nil
}

func (e *forceModelCaptureExecutor) ExecuteStream(_ context.Context, _ *auth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record(req)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"resp-1","output":[]}}`)}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *forceModelCaptureExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) {
	return a, nil
}

func (e *forceModelCaptureExecutor) CountTokens(_ context.Context, _ *auth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req)
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":1}`)}, nil
}

func (e *forceModelCaptureExecutor) HttpRequest(context.Context, *auth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func newForceModelServer(t *testing.T, attributes map[string]string, maxBodyBytes int64) (*Server, *forceModelCaptureExecutor) {
	t.Helper()
	cfg := &config.Config{SDKConfig: config.SDKConfig{
		APIKeys: []string{forceTestKey, forceTestPlainKey},
		APIKeyEntries: []config.AccessAPIKeyEntry{
			{APIKey: forceTestKey, ForceModel: forceTestModel},
			{APIKey: forceTestPlainKey},
		},
	}}
	cfg.MaxRequestBodyBytes = maxBodyBytes
	server := newTestServerWithConfig(t, cfg)
	capture := &forceModelCaptureExecutor{}
	server.handlers.AuthManager.RegisterExecutor(capture)
	credential := &auth.Auth{ID: "force-model-" + t.Name(), Provider: "codex", Status: auth.StatusActive, Attributes: attributes}
	if _, errRegister := server.handlers.AuthManager.Register(t.Context(), credential); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: forceTestModel}, {ID: forceTestRequested}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	return server, capture
}

func gzipBody(t *testing.T, body []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	if _, errWrite := writer.Write(body); errWrite != nil {
		t.Fatalf("gzip: %v", errWrite)
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatalf("gzip: %v", errClose)
	}
	return out.Bytes()
}

func zstdBody(t *testing.T, body []byte) []byte {
	t.Helper()
	encoder, errEncoder := zstd.NewWriter(nil)
	if errEncoder != nil {
		t.Fatalf("zstd: %v", errEncoder)
	}
	defer func() { _ = encoder.Close() }()
	return encoder.EncodeAll(body, nil)
}

func serveForceModelRequest(server *Server, key, path, contentType, encoding string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, req)
	return recorder
}

// assertForcedExecution fails unless exactly one execution ran on the forced
// model and its payload names no other model.
func assertForcedExecution(t *testing.T, recorder *httptest.ResponseRecorder, calls []forceModelExecution) {
	t.Helper()
	if recorder.Code != http.StatusOK || len(calls) != 1 {
		t.Fatalf("status = %d, executions = %d, want 200 and 1; body = %s", recorder.Code, len(calls), recorder.Body.String())
	}
	if calls[0].model != forceTestModel {
		t.Fatalf("executed model = %q, want %q", calls[0].model, forceTestModel)
	}
	if bytes.Contains(calls[0].payload, []byte(forceTestRequested)) {
		t.Fatalf("payload still names the requested model: %s", calls[0].payload)
	}
}

// assertForcedRefusal fails unless the force-model policy itself refused the request.
func assertForcedRefusal(t *testing.T, recorder *httptest.ResponseRecorder, calls []forceModelExecution, wantStatus int) {
	t.Helper()
	if len(calls) != 0 {
		t.Fatalf("executed model %q, want the request refused", calls[0].model)
	}
	code := ojson.GetBytes(recorder.Body.Bytes(), "error.code").String()
	if recorder.Code != wantStatus || code != "force_model_not_applicable" {
		t.Fatalf("status = %d, code = %q, want %d force_model_not_applicable; body = %s", recorder.Code, code, wantStatus, recorder.Body.String())
	}
}

var forceModelTextEndpoints = []struct{ path, body string }{
	{"/v1/messages", `{"model":"force-test-expensive","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	{"/v1/chat/completions", `{"model":"force-test-expensive","messages":[{"role":"user","content":"hi"}]}`},
	{"/v1/responses", `{"model":"force-test-expensive","input":[{"type":"message","role":"user","content":"hi"}]}`},
}

func TestForceModelAppliesToEncodedBodies(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 0)
	encodings := []struct {
		header string
		encode func([]byte) []byte
	}{
		{"", func(b []byte) []byte { return b }},
		{"identity", func(b []byte) []byte { return b }},
		{"gzip", func(b []byte) []byte { return gzipBody(t, b) }},
		{"GZIP", func(b []byte) []byte { return gzipBody(t, b) }},
		{"x-gzip", func(b []byte) []byte { return gzipBody(t, b) }},
		{"zstd", func(b []byte) []byte { return zstdBody(t, b) }},
		{"gzip, zstd", func(b []byte) []byte { return zstdBody(t, gzipBody(t, b)) }},
		// ReadRequestBody accepts plain JSON that is mislabelled as encoded.
		{"gzip", func(b []byte) []byte { return b }},
	}
	for _, endpoint := range forceModelTextEndpoints {
		for _, encoding := range encodings {
			t.Run(endpoint.path+"/"+encoding.header, func(t *testing.T) {
				body := encoding.encode([]byte(endpoint.body))
				recorder := serveForceModelRequest(server, forceTestKey, endpoint.path, "application/json", encoding.header, body)
				assertForcedExecution(t, recorder, capture.take())

				recorder = serveForceModelRequest(server, forceTestPlainKey, endpoint.path, "application/json", encoding.header, body)
				calls := capture.take()
				if recorder.Code != http.StatusOK || len(calls) != 1 || calls[0].model != forceTestRequested {
					t.Fatalf("plain key: status = %d, executions = %+v, want the requested model", recorder.Code, calls)
				}
			})
		}
	}
}

func TestForceModelRejectsUndecodableAndOversizedBodies(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 512)
	for _, endpoint := range forceModelTextEndpoints {
		t.Run(endpoint.path, func(t *testing.T) {
			recorder := serveForceModelRequest(server, forceTestKey, endpoint.path, "application/json", "br", []byte("not brotli"))
			assertForcedRefusal(t, recorder, capture.take(), http.StatusBadRequest)

			large, errMarshal := json.Marshal(map[string]any{"model": forceTestRequested, "input": strings.Repeat("a", 4096)})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			recorder = serveForceModelRequest(server, forceTestKey, endpoint.path, "application/json", "gzip", gzipBody(t, large))
			assertForcedRefusal(t, recorder, capture.take(), http.StatusRequestEntityTooLarge)
		})
	}
}

func TestForceModelIgnoresContentTypeAndSuppliesMissingModel(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 0)
	for _, endpoint := range forceModelTextEndpoints {
		for _, contentType := range []string{"", "text/plain", "application/vnd.api+json", "application/x-www-form-urlencoded"} {
			t.Run(endpoint.path+"/content-type="+contentType, func(t *testing.T) {
				recorder := serveForceModelRequest(server, forceTestKey, endpoint.path, contentType, "", []byte(endpoint.body))
				assertForcedExecution(t, recorder, capture.take())
			})
		}
		for _, model := range []string{"", `"model":null,`, `"model":"",`, `"model":["force-test-expensive"],`} {
			t.Run(endpoint.path+"/model="+model, func(t *testing.T) {
				body := strings.Replace(endpoint.body, `"model":"force-test-expensive",`, model, 1)
				recorder := serveForceModelRequest(server, forceTestKey, endpoint.path, "application/json", "", []byte(body))
				assertForcedExecution(t, recorder, capture.take())
			})
		}
	}
}

func TestForceModelRejectsAmbiguousBodies(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 0)
	for _, endpoint := range forceModelTextEndpoints {
		rest := strings.TrimPrefix(endpoint.body, `{"model":"force-test-expensive",`)
		for name, body := range map[string]string{
			"duplicate model": `{"model":"x","model":"force-test-expensive",` + rest,
			"escaped model":   `{"mod\u0065l":"force-test-expensive",` + rest,
			"folded model":    `{"Model":"force-test-expensive",` + rest,
			"trailing data":   endpoint.body + `garbage`,
			"leading data":    "\ufeff" + endpoint.body,
			"array":           `[` + endpoint.body + `]`,
			"empty":           ``,
		} {
			t.Run(endpoint.path+"/"+name, func(t *testing.T) {
				recorder := serveForceModelRequest(server, forceTestKey, endpoint.path, "application/json", "", []byte(body))
				assertForcedRefusal(t, recorder, capture.take(), http.StatusBadRequest)
			})
		}
	}
}

func TestForceModelDropsAlternateModelLists(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 0)
	for _, endpoint := range forceModelTextEndpoints {
		t.Run(endpoint.path, func(t *testing.T) {
			body := strings.Replace(endpoint.body, `{`, `{"models":["force-test-expensive"],"fallbacks":[{"model":"force-test-expensive"}],`, 1)
			recorder := serveForceModelRequest(server, forceTestKey, endpoint.path, "application/json", "", []byte(body))
			assertForcedExecution(t, recorder, capture.take())
		})
	}
}

func TestForceModelAppliesToGeminiPaths(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 0)
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	for _, method := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
		t.Run(method, func(t *testing.T) {
			path := "/v1beta/models/force-test-expensive:" + method
			recorder := serveForceModelRequest(server, forceTestKey, path, "application/json", "", body)
			assertForcedExecution(t, recorder, capture.take())

			recorder = serveForceModelRequest(server, forceTestPlainKey, path, "application/json", "", body)
			if calls := capture.take(); recorder.Code != http.StatusOK || len(calls) != 1 || calls[0].model != forceTestRequested {
				t.Fatalf("plain key: status = %d, executions = %+v, want the requested model", recorder.Code, calls)
			}
		})
	}
	t.Run("gzip", func(t *testing.T) {
		recorder := serveForceModelRequest(server, forceTestKey, "/v1beta/models/force-test-expensive:generateContent", "application/json", "gzip", gzipBody(t, body))
		assertForcedExecution(t, recorder, capture.take())
	})
	t.Run("interactions agent", func(t *testing.T) {
		recorder := serveForceModelRequest(server, forceTestKey, "/v1beta/interactions", "application/json", "", []byte(`{"agent":"deep-research","input":"hi"}`))
		assertForcedRefusal(t, recorder, capture.take(), http.StatusForbidden)
	})
}

func TestForceModelRejectsFormBodies(t *testing.T) {
	server, capture := newForceModelServer(t, nil, 0)
	multipartBody := "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ngpt-image-2\r\n" +
		"--b\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nhi\r\n--b--\r\n"
	for _, tt := range []struct{ path, contentType, body string }{
		{"/v1/images/edits", "multipart/form-data; boundary=b", multipartBody},
		{"/openai/v1/videos", "multipart/form-data; boundary=b", multipartBody},
		{"/openai/v1/videos", "application/x-www-form-urlencoded", "model=grok-imagine-video&prompt=hi"},
	} {
		t.Run(tt.path+"/"+tt.contentType, func(t *testing.T) {
			recorder := serveForceModelRequest(server, forceTestKey, tt.path, tt.contentType, "", []byte(tt.body))
			assertForcedRefusal(t, recorder, capture.take(), http.StatusBadRequest)
		})
	}

	// Media endpoints fall back to their own default model when none is named.
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits", "/v1/videos", "/openai/v1/videos", "/v1/audio/speech", "/v1/tts"} {
		t.Run(path+"/default model", func(t *testing.T) {
			recorder := serveForceModelRequest(server, forceTestKey, path, "application/json", "", []byte(`{"prompt":"hi","input":"hi"}`))
			if calls := capture.take(); len(calls) != 0 || recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), forceTestModel) {
				t.Fatalf("status = %d, executions = %+v, want 400 naming the forced model; body = %s", recorder.Code, calls, recorder.Body.String())
			}
		})
	}
	// Valid JSON that is also a valid form must not be parsed as the form.
	t.Run("json form polyglot", func(t *testing.T) {
		recorder := serveForceModelRequest(server, forceTestKey, "/openai/v1/videos", "application/x-www-form-urlencoded", "", []byte(`{"a":"&model=grok-imagine-video&prompt=hi&"}`))
		if calls := capture.take(); len(calls) != 0 || !strings.Contains(recorder.Body.String(), forceTestModel) {
			t.Fatalf("status = %d, executions = %+v, want a refusal naming the forced model; body = %s", recorder.Code, calls, recorder.Body.String())
		}
	})
}

func TestForceModelAppliesToResponsesWebsocketTurns(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		for _, upstream := range []string{"http", "websocket"} {
			t.Run(path+"/"+upstream, func(t *testing.T) {
				attributes := map[string]string{}
				if upstream == "websocket" {
					attributes["websockets"] = "true"
				}
				server, capture := newForceModelServer(t, attributes, 0)
				var requests sync.WaitGroup
				httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					defer requests.Done()
					server.engine.ServeHTTP(w, r)
				}))
				defer func() {
					httpServer.Close()
					requests.Wait()
				}()

				for _, key := range []string{forceTestKey, forceTestPlainKey} {
					conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http")+path, http.Header{"Authorization": {"Bearer " + key}})
					if errDial != nil {
						t.Fatalf("dial: %v", errDial)
					}
					defer func() { _ = conn.Close() }()
					turn := func(payload string) (string, []forceModelExecution) {
						t.Helper()
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
							t.Fatalf("write turn: %v", errWrite)
						}
						if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
							t.Fatalf("set read deadline: %v", errDeadline)
						}
						_, message, errRead := conn.ReadMessage()
						if errRead != nil {
							t.Fatalf("read turn: %v", errRead)
						}
						return ojson.GetBytes(message, "type").String(), capture.take()
					}
					want := forceTestModel
					if key == forceTestPlainKey {
						want = forceTestRequested
					}
					for _, payload := range []string{
						`{"type":"response.create","model":"force-test-expensive","input":[{"type":"message","role":"user","content":"one"}]}`,
						`{"type":"response.create","input":[{"type":"message","role":"user","content":"two"}]}`,
						`{"type":"response.create","model":"force-test-expensive","input":[{"type":"message","role":"user","content":"three"}]}`,
					} {
						event, calls := turn(payload)
						if event != "response.completed" || len(calls) != 1 || calls[0].model != want || ojson.GetBytes(calls[0].payload, "model").String() != want {
							t.Fatalf("key %s: event = %q, executions = %+v, want one on %q", key, event, calls, want)
						}
					}
					if key == forceTestKey {
						event, calls := turn(`{"type":"response.create","model":"x","model":"force-test-expensive","input":[]}`)
						if event != "error" || len(calls) != 0 {
							t.Fatalf("duplicate model: event = %q, executions = %+v, want an error", event, calls)
						}
					}
					if errClose := conn.Close(); errClose != nil {
						t.Fatalf("close: %v", errClose)
					}
				}
			})
		}
	}
}

// The live handlers need a Codex OAuth upstream, so these check what the
// middleware hands to them.
func TestForceModelRewritesRealtimeAndUnknownRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := json.RawMessage(`{"type":"realtime","model":"gpt-5.6-luna"}`)
	for _, tt := range []struct {
		name, path, body string
		clientSecret     bool
		wantStatus       int
		wantBody         string
	}{
		{name: "call session", path: "/v1/realtime/calls", body: `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-realtime"}}`, wantStatus: 200, wantBody: `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-5.6-luna"}}`},
		{name: "call top-level model", path: "/v1/live", body: `{"sdp":"v=0","model":"gpt-realtime"}`, wantStatus: 200, wantBody: `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-5.6-luna"}}`},
		{name: "call without model", path: "/v1/realtime", body: `{"sdp":"v=0"}`, wantStatus: 200, wantBody: `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-5.6-luna"}}`},
		{name: "raw sdp", path: "/v1/realtime/calls", body: "v=0\r\n", wantStatus: 400},
		{name: "raw sdp with client secret", path: "/v1/realtime/calls", body: "v=0\r\n", clientSecret: true, wantStatus: 200, wantBody: "v=0\r\n"},
		{name: "client secret session", path: "/v1/realtime/client_secrets", body: `{"session":{"model":"gpt-realtime"}}`, wantStatus: 200, wantBody: `{"session":{"model":"gpt-5.6-luna"}}`},
		{name: "client secret default session", path: "/v1/realtime/client_secrets", body: ``, wantStatus: 200, wantBody: `{"session":{"type":"realtime","model":"gpt-5.6-luna"}}`},
		{name: "legacy session", path: "/v1/realtime/sessions", body: ``, wantStatus: 200, wantBody: `{"model":"gpt-5.6-luna"}`},
		{name: "alpha search without model", path: "/v1/alpha/search", body: `{"id":"s"}`, wantStatus: 200, wantBody: `{"id":"s","model":"gpt-5.6-luna"}`},
		{name: "unclassified route", path: "/v1/brand-new", body: `{"model":"x"}`, wantStatus: 403},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := accessModelOverrideTestServer()
			engine := gin.New()
			engine.Use(func(c *gin.Context) {
				c.Set("userApiKey", "sk-mengzhe")
				if tt.clientSecret {
					c.Set(codexlive.ClientSecretSessionContextKey, secret)
				}
			}, server.accessModelOverrideMiddleware())
			engine.POST(tt.path, func(c *gin.Context) {
				payload, _ := io.ReadAll(c.Request.Body)
				c.Data(http.StatusOK, "application/octet-stream", payload)
			})
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body)))
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
			if tt.wantStatus == http.StatusOK && recorder.Body.String() != tt.wantBody {
				t.Fatalf("body = %s, want %s", recorder.Body.String(), tt.wantBody)
			}
		})
	}
}
