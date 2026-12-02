package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// codexOverloadWithRetryEvent is the frame shape the ChatGPT backend sends today.
const codexOverloadWithRetryEvent = `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","headers":{"retry-after":"348","retry-after-ms":"348000"},"message":"Our servers are currently overloaded. Please try again later.","param":null},"sequence_number":3}`

func TestIsCodexServerOverloadError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"websocket frame with retry headers", statusErr{code: http.StatusServiceUnavailable, msg: codexOverloadWithRetryEvent}, true},
		{"terminal mapping without headers", statusErr{code: http.StatusBadGateway, msg: codexOverloadEvent}, true},
		{"generic 502 server error", statusErr{code: http.StatusBadGateway, msg: `{"error":{"type":"server_error","code":"server_error"}}`}, false},
		{"usage limit", statusErr{code: http.StatusTooManyRequests, msg: `{"error":{"type":"usage_limit_reached"}}`}, false},
		{"plain error", errors.New("server_is_overloaded"), false},
		{"wrapped", fmt.Errorf("attempt: %w", statusErr{code: http.StatusServiceUnavailable, msg: codexOverloadEvent}), true},
	}
	for _, tc := range cases {
		if got := isCodexServerOverloadError(tc.err); got != tc.want {
			t.Errorf("%s: isCodexServerOverloadError = %t, want %t", tc.name, got, tc.want)
		}
	}
}

type fakeCodexClock struct{ now time.Time }

func (c *fakeCodexClock) Now() time.Time          { return c.now }
func (c *fakeCodexClock) advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestCodexOverloadRotator() (*codexOverloadKeyRotator, *fakeCodexClock) {
	clock := &fakeCodexClock{now: time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC)}
	rotator := newCodexOverloadKeyRotator()
	rotator.now = clock.Now
	counter := 0
	rotator.newKey = func() string {
		counter++
		return fmt.Sprintf("rotated-%d", counter)
	}
	return rotator, clock
}

// useFreshCodexOverloadRotator isolates the process-wide rotator for one test.
func useFreshCodexOverloadRotator(t *testing.T) *codexOverloadKeyRotator {
	t.Helper()
	previous := globalCodexOverloadKeyRotator
	globalCodexOverloadKeyRotator = newCodexOverloadKeyRotator()
	t.Cleanup(func() { globalCodexOverloadKeyRotator = previous })
	return globalCodexOverloadKeyRotator
}

func TestCodexOverloadKeyRotator_StickyOverloadRotatesConversation(t *testing.T) {
	rotator, _ := newTestCodexOverloadRotator()
	if got := rotator.resolve("conv-a"); got != "conv-a" {
		t.Fatalf("resolve before any overload = %q, want source key", got)
	}
	modelWide, next := rotator.noteOverload("gpt-6.2-astra", "conv-a")
	if modelWide || next != "rotated-1" {
		t.Fatalf("first overload = (%t, %q), want sticky rotation to rotated-1", modelWide, next)
	}
	if got := rotator.resolve("conv-a"); got != "rotated-1" {
		t.Fatalf("resolve after rotation = %q, want rotated-1", got)
	}
}

func TestCodexOverloadKeyRotator_SecondKeyWithinWindowIsModelWide(t *testing.T) {
	rotator, clock := newTestCodexOverloadRotator()
	rotator.noteOverload("gpt-6.2-astra", "conv-a")
	clock.advance(time.Minute)
	modelWide, next := rotator.noteOverload("gpt-6.2-astra", "rotated-1")
	if !modelWide {
		t.Fatal("a refusal of the rotated key within the window must be treated as model-wide")
	}
	if next != "rotated-1" {
		t.Fatalf("model-wide overload must not rotate again, got %q", next)
	}
	// Another model is tracked independently.
	if modelWide, _ := rotator.noteOverload("gpt-6.2-sol", "conv-b"); modelWide {
		t.Fatal("overloads of different models must not combine")
	}
}

func TestCodexOverloadKeyRotator_SuccessInBetweenKeepsNextOverloadSticky(t *testing.T) {
	rotator, clock := newTestCodexOverloadRotator()
	rotator.noteOverload("gpt-6.2-astra", "conv-a")
	clock.advance(time.Minute)
	rotator.noteSuccess("GPT-6.2-Astra")
	modelWide, next := rotator.noteOverload("gpt-6.2-astra", "conv-b")
	if modelWide {
		t.Fatal("a completed request in between must reset the model-wide signal")
	}
	if next != "rotated-2" {
		t.Fatalf("second conversation = %q, want its own rotation rotated-2", next)
	}
}

func TestCodexOverloadKeyRotator_WindowExpiryKeepsOverloadSticky(t *testing.T) {
	rotator, clock := newTestCodexOverloadRotator()
	rotator.noteOverload("gpt-6.2-astra", "conv-a")
	clock.advance(codexOverloadModelWideWindow + time.Second)
	modelWide, next := rotator.noteOverload("gpt-6.2-astra", "rotated-1")
	if modelWide {
		t.Fatal("an overload outside the window must stay sticky")
	}
	if next != "rotated-2" {
		t.Fatalf("sticky overload of the rotated key = %q, want rotated-2", next)
	}
	if got := rotator.resolve("conv-a"); got != "rotated-2" {
		t.Fatalf("resolve = %q, want rotated-2", got)
	}
}

func TestCodexOverloadKeyRotator_ConcurrentFailuresRotateOnce(t *testing.T) {
	rotator, _ := newTestCodexOverloadRotator()
	rotator.noteOverload("gpt-6.2-astra", "conv-a")
	// A concurrent request that still used the old key fails afterwards.
	modelWide, next := rotator.noteOverload("gpt-6.2-astra", "conv-a")
	if modelWide {
		t.Fatal("the same key failing twice is not a model-wide signal")
	}
	if next != "rotated-1" {
		t.Fatalf("late failure of the old key = %q, want the existing rotated-1", next)
	}
	if got := rotator.resolve("conv-a"); got != "rotated-1" {
		t.Fatalf("resolve = %q, want rotated-1", got)
	}
}

func TestCodexOverloadKeyRotator_IdleRotationExpires(t *testing.T) {
	rotator, clock := newTestCodexOverloadRotator()
	rotator.noteOverload("gpt-6.2-astra", "conv-a")
	clock.advance(codexOverloadKeyRotationIdleTTL + time.Minute)
	if got := rotator.resolve("conv-a"); got != "conv-a" {
		t.Fatalf("resolve after idle TTL = %q, want source key", got)
	}
	if len(rotator.sourceOf) != 0 || len(rotator.current) != 0 {
		t.Fatalf("expired rotation must be dropped, current=%v sourceOf=%v", rotator.current, rotator.sourceOf)
	}
}

func TestCodexOverloadKeyRotator_BoundedEntries(t *testing.T) {
	rotator, clock := newTestCodexOverloadRotator()
	for i := 0; i < codexOverloadKeyRotationMaxEntries+10; i++ {
		clock.advance(codexOverloadModelWideWindow + time.Second)
		rotator.noteOverload("gpt-6.2-astra", fmt.Sprintf("conv-%d", i))
	}
	if len(rotator.current) > codexOverloadKeyRotationMaxEntries {
		t.Fatalf("current entries = %d, want <= %d", len(rotator.current), codexOverloadKeyRotationMaxEntries)
	}
	if len(rotator.sourceOf) != len(rotator.current) {
		t.Fatalf("reverse map size %d must match current %d", len(rotator.sourceOf), len(rotator.current))
	}
}

// codexRotationUpstream is a websocket upstream that refuses chosen session keys
// with server_is_overloaded and serves every other key.
type codexRotationUpstream struct {
	mu            sync.Mutex
	sessions      []string
	cacheKeys     []string
	refuse        func(session string) bool
	overloadFrame string
}

func (u *codexRotationUpstream) seen() ([]string, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.sessions...), append([]string(nil), u.cacheKeys...)
}

func newCodexRotationUpstream(t *testing.T, refuse func(session string) bool) (*httptest.Server, *codexRotationUpstream) {
	t.Helper()
	upstream := &codexRotationUpstream{refuse: refuse, overloadFrame: codexOverloadWithRetryEvent}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session := headerValueCaseInsensitive(r.Header, "session_id")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, message, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read websocket message: %v", errRead)
			return
		}
		upstream.mu.Lock()
		upstream.sessions = append(upstream.sessions, session)
		upstream.cacheKeys = append(upstream.cacheKeys, ojson.GetBytesNoCopy(message, "prompt_cache_key").String())
		overloadFrame := upstream.overloadFrame
		upstream.mu.Unlock()
		frames := []string{codexCreatedEvent, codexInProgressEvent, codexOutputAddedEvent, codexOutputDeltaEvent, codexCompletedEventBody}
		if upstream.refuse(session) {
			frames = []string{codexCreatedEvent, codexInProgressEvent, overloadFrame}
		}
		for _, frame := range frames {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
		}
		// Keep the socket open briefly so the client reads every frame.
		_, _, _ = conn.ReadMessage()
	}))
	return server, upstream
}

func codexRotationOAuthAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "codex-oauth-rotation",
		Provider: "codex",
		Attributes: map[string]string{
			"base_url":                     baseURL,
			"websockets":                   "true",
			cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
		},
		Metadata: map[string]any{"access_token": "oauth-token"},
	}
}

func codexRotationRequest() (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	return cliproxyexecutor.Request{
			Model:   "gpt-5.6-terra",
			Payload: []byte(`{"model":"gpt-5.6-terra","prompt_cache_key":"conv-source","input":[{"type":"message","role":"user","content":"hello"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("openai-response"),
			Stream:       true,
		}
}

func requestScoped(err error) bool {
	var scoped cliproxyexecutor.RequestScopedError
	return errors.As(err, &scoped) && scoped.IsRequestScoped()
}

func TestCodexAutoExecutor_BootstrapOverloadRetriesOnRotatedKey(t *testing.T) {
	rotator := useFreshCodexOverloadRotator(t)
	server, upstream := newCodexRotationUpstream(t, func(session string) bool { return session == "conv-source" })
	defer server.Close()

	req, opts := codexRotationRequest()
	result, err := NewCodexAutoExecutor(codexBufferingConfig(true)).ExecuteStream(context.Background(), codexRotationOAuthAuth(server.URL), req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v, want transparent retry on a fresh key", err)
	}
	payload, streamErr := drainChunks(result)
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	if !strings.Contains(payload, "hi") {
		t.Fatalf("payload = %q, want the retried response", payload)
	}
	sessions, cacheKeys := upstream.seen()
	if len(sessions) != 2 {
		t.Fatalf("handshakes = %v, want 2", sessions)
	}
	if sessions[0] != "conv-source" || sessions[1] == "conv-source" || sessions[1] == "" {
		t.Fatalf("sessions = %v, want the derived key then a fresh one", sessions)
	}
	if cacheKeys[1] != sessions[1] {
		t.Fatalf("retry prompt_cache_key = %q, want it to match session %q", cacheKeys[1], sessions[1])
	}
	if got := rotator.resolve("conv-source"); got != sessions[1] {
		t.Fatalf("later requests resolve to %q, want %q", got, sessions[1])
	}
}

func TestCodexAutoExecutor_RepeatedOverloadOnFreshKeyKeepsCooldown(t *testing.T) {
	useFreshCodexOverloadRotator(t)
	server, upstream := newCodexRotationUpstream(t, func(string) bool { return true })
	defer server.Close()

	req, opts := codexRotationRequest()
	result, err := NewCodexAutoExecutor(codexBufferingConfig(true)).ExecuteStream(context.Background(), codexRotationOAuthAuth(server.URL), req, opts)
	if err == nil || result != nil {
		t.Fatalf("ExecuteStream() = (%v, %v), want the overload after one retry", result, err)
	}
	if got := statusCodeFromTestError(t, err); got != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", got)
	}
	if requestScoped(err) {
		t.Fatal("a model-wide overload must keep the normal cooldown classification")
	}
	if sessions, _ := upstream.seen(); len(sessions) != 2 {
		t.Fatalf("handshakes = %v, want exactly one retry", sessions)
	}
}

func TestCodexAutoExecutor_InStreamOverloadRotatesAndSkipsCooldown(t *testing.T) {
	for name, frame := range map[string]string{"with retry headers (503)": codexOverloadWithRetryEvent, "without headers (502)": codexOverloadEvent} {
		t.Run(name, func(t *testing.T) { testCodexInStreamOverloadRotation(t, frame) })
	}
}

func testCodexInStreamOverloadRotation(t *testing.T, overloadFrame string) {
	rotator := useFreshCodexOverloadRotator(t)
	refused := map[string]bool{"conv-source": true}
	var mu sync.Mutex
	server, upstream := newCodexRotationUpstream(t, func(session string) bool {
		mu.Lock()
		defer mu.Unlock()
		return refused[session]
	})
	defer server.Close()
	upstream.mu.Lock()
	upstream.overloadFrame = overloadFrame
	upstream.mu.Unlock()

	exec := NewCodexAutoExecutor(&config.Config{})
	req, opts := codexRotationRequest()
	result, err := exec.ExecuteStream(context.Background(), codexRotationOAuthAuth(server.URL), req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v, want an in-stream failure without buffering", err)
	}
	_, streamErr := drainChunks(result)
	if streamErr == nil {
		t.Fatal("expected the in-stream overload")
	}
	if !requestScoped(streamErr) {
		t.Fatalf("sticky in-stream overload must be request-scoped, got %#v", streamErr)
	}
	if got := statusCodeFromTestError(t, streamErr); got != http.StatusServiceUnavailable && got != http.StatusBadGateway {
		t.Fatalf("status = %d, want the upstream classification preserved for the client", got)
	}
	if !strings.Contains(streamErr.Error(), "server_is_overloaded") {
		t.Fatalf("error = %q, want the upstream body preserved", streamErr.Error())
	}
	rotated := rotator.resolve("conv-source")
	if rotated == "conv-source" {
		t.Fatal("the conversation must move to a fresh key")
	}

	// The next request of the same conversation goes out on the rotated key.
	result, err = exec.ExecuteStream(context.Background(), codexRotationOAuthAuth(server.URL), req, opts)
	if err != nil {
		t.Fatalf("second ExecuteStream() error = %v", err)
	}
	if _, streamErr = drainChunks(result); streamErr != nil {
		t.Fatalf("second stream error = %v", streamErr)
	}
	sessions, _ := upstream.seen()
	if len(sessions) != 2 || sessions[1] != rotated {
		t.Fatalf("sessions = %v, want the second request on %q", sessions, rotated)
	}
}

func TestCodexAutoExecutor_OverloadKeyRotationCanBeDisabled(t *testing.T) {
	useFreshCodexOverloadRotator(t)
	server, upstream := newCodexRotationUpstream(t, func(string) bool { return true })
	defer server.Close()

	cfg := codexBufferingConfig(true)
	cfg.Codex.DisableOverloadKeyRotation = true
	req, opts := codexRotationRequest()
	_, err := NewCodexAutoExecutor(cfg).ExecuteStream(context.Background(), codexRotationOAuthAuth(server.URL), req, opts)
	if err == nil {
		t.Fatal("expected the overload")
	}
	if requestScoped(err) {
		t.Fatal("disabled rotation must not change the error classification")
	}
	if sessions, _ := upstream.seen(); len(sessions) != 1 || sessions[0] != "conv-source" {
		t.Fatalf("sessions = %v, want a single attempt on the derived key", sessions)
	}
}

func TestCodexAutoExecutor_APIKeyCredentialsAreNotRotated(t *testing.T) {
	useFreshCodexOverloadRotator(t)
	server, upstream := newCodexRotationUpstream(t, func(string) bool { return true })
	defer server.Close()

	auth := codexRotationOAuthAuth(server.URL)
	auth.Attributes["api_key"] = "sk-test"
	delete(auth.Attributes, cliproxyauth.AttributeAuthKind)
	req, opts := codexRotationRequest()
	_, err := NewCodexAutoExecutor(codexBufferingConfig(true)).ExecuteStream(context.Background(), auth, req, opts)
	if err == nil {
		t.Fatal("expected the overload")
	}
	if sessions, _ := upstream.seen(); len(sessions) != 1 {
		t.Fatalf("sessions = %v, want no retry for API-key credentials", sessions)
	}
}

func TestCodexOverloadKeyRotationEligibility(t *testing.T) {
	auth := codexRotationOAuthAuth("http://example.invalid")
	req, _ := codexRotationRequest()
	if !codexOverloadKeyRotationEligible(context.Background(), &config.Config{}, auth, req) {
		t.Fatal("plain OAuth Responses request must be eligible")
	}
	chained := req
	chained.Payload = []byte(`{"model":"gpt-5.6-terra","previous_response_id":"resp_1","input":[]}`)
	if codexOverloadKeyRotationEligible(context.Background(), &config.Config{}, auth, chained) {
		t.Fatal("previous_response_id chains must stay on their backend")
	}
}
