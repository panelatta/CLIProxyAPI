package executor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// The ChatGPT Codex backend routes every request by its session/prompt-cache key
// (prompt_cache_key, session_id and Conversation_id all carry the same value).
// When the backend group behind one key is saturated it keeps answering
// server_is_overloaded for that conversation while other keys are served
// normally. Retrying the same conversation therefore keeps failing, and the
// generic transient cooldown turns that single sticky failure into a
// model-wide outage for the only credential.
//
// The rotator below remembers a fresh upstream key per source key after such a
// rejection, so the conversation is routed elsewhere from then on. An overload
// that already hit a different key of the same model shortly before, with no
// request of that model completing in between, is treated as a genuine
// model-wide overload and keeps the normal cooldown handling.
const (
	codexOverloadKeyRotationIdleTTL    = 24 * time.Hour
	codexOverloadModelWideWindow       = 5 * time.Minute
	codexOverloadKeyRotationMaxEntries = 4096
)

type codexRotatedKey struct {
	key      string
	lastUsed time.Time
}

type codexOverloadMark struct {
	key string
	at  time.Time
}

type codexOverloadKeyRotator struct {
	mu       sync.Mutex
	now      func() time.Time
	newKey   func() string
	current  map[string]codexRotatedKey   // source key -> rotated upstream key
	sourceOf map[string]string            // rotated upstream key -> source key
	lastHit  map[string]codexOverloadMark // model -> most recent overloaded upstream key
}

func newCodexOverloadKeyRotator() *codexOverloadKeyRotator {
	return &codexOverloadKeyRotator{
		now:      time.Now,
		newKey:   func() string { return uuid.NewString() },
		current:  make(map[string]codexRotatedKey),
		sourceOf: make(map[string]string),
		lastHit:  make(map[string]codexOverloadMark),
	}
}

var globalCodexOverloadKeyRotator = newCodexOverloadKeyRotator()

// resolve returns the upstream key to use for source: the rotated key when the
// conversation was moved away from an overloaded backend, otherwise source.
func (r *codexOverloadKeyRotator) resolve(source string) string {
	source = strings.TrimSpace(source)
	if r == nil || source == "" {
		return source
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	entry, ok := r.current[source]
	if !ok {
		return source
	}
	if now.Sub(entry.lastUsed) > codexOverloadKeyRotationIdleTTL {
		r.dropLocked(source)
		return source
	}
	entry.lastUsed = now
	r.current[source] = entry
	return entry.key
}

// noteOverload records that usedKey was refused with server_is_overloaded for
// model. It reports whether the rejection looks model-wide (another upstream key
// of the same model was refused within the window). For a sticky rejection it
// rotates the conversation to a fresh key, unless a concurrent request already
// did, and returns the key now in effect.
func (r *codexOverloadKeyRotator) noteOverload(model, usedKey string) (modelWide bool, rotatedKey string) {
	usedKey = strings.TrimSpace(usedKey)
	if r == nil || usedKey == "" {
		return false, ""
	}
	model = strings.ToLower(strings.TrimSpace(model))
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()

	if last, ok := r.lastHit[model]; ok && last.key != usedKey && now.Sub(last.at) <= codexOverloadModelWideWindow {
		modelWide = true
	}
	r.lastHit[model] = codexOverloadMark{key: usedKey, at: now}

	source := usedKey
	if mapped, ok := r.sourceOf[usedKey]; ok {
		source = mapped
	}
	effective := source
	if entry, ok := r.current[source]; ok {
		effective = entry.key
	}
	if modelWide {
		return true, effective
	}
	if effective != usedKey {
		// Another request of this conversation already moved it to a new key.
		return false, effective
	}

	r.pruneLocked(now)
	next := r.newKey()
	// Superseded keys keep their reverse mapping so a late failure reported on
	// one of them is still attributed to this conversation.
	r.current[source] = codexRotatedKey{key: next, lastUsed: now}
	r.sourceOf[next] = source
	return false, next
}

// noteSuccess forgets the model's last overload: a completed request shows the
// model is being served, so a later refusal of another key is sticky again
// rather than evidence of a model-wide overload.
func (r *codexOverloadKeyRotator) noteSuccess(model string) {
	if r == nil {
		return
	}
	model = strings.ToLower(strings.TrimSpace(model))
	r.mu.Lock()
	delete(r.lastHit, model)
	r.mu.Unlock()
}

func (r *codexOverloadKeyRotator) dropLocked(source string) {
	delete(r.current, source)
	for rotated, owner := range r.sourceOf {
		if owner == source {
			delete(r.sourceOf, rotated)
		}
	}
}

func (r *codexOverloadKeyRotator) pruneLocked(now time.Time) {
	for source, entry := range r.current {
		if now.Sub(entry.lastUsed) > codexOverloadKeyRotationIdleTTL {
			r.dropLocked(source)
		}
	}
	for len(r.current) >= codexOverloadKeyRotationMaxEntries {
		oldestSource := ""
		var oldest time.Time
		for source, entry := range r.current {
			if oldestSource == "" || entry.lastUsed.Before(oldest) {
				oldestSource, oldest = source, entry.lastUsed
			}
		}
		r.dropLocked(oldestSource)
	}
	for model, mark := range r.lastHit {
		if now.Sub(mark.at) > codexOverloadModelWideWindow {
			delete(r.lastHit, model)
		}
	}
}

// codexPromptCacheKeyTrace records, for one upstream attempt, which source key
// the request derived and which upstream key was actually sent. Its presence in
// the context also marks the attempt as eligible for key rotation.
type codexPromptCacheKeyTrace struct {
	mu     sync.Mutex
	source string
	used   string
}

type codexPromptCacheKeyTraceContextKey struct{}

func withCodexPromptCacheKeyTrace(ctx context.Context, trace *codexPromptCacheKeyTrace) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexPromptCacheKeyTraceContextKey{}, trace)
}

func codexPromptCacheKeyTraceFrom(ctx context.Context) *codexPromptCacheKeyTrace {
	if ctx == nil {
		return nil
	}
	trace, _ := ctx.Value(codexPromptCacheKeyTraceContextKey{}).(*codexPromptCacheKeyTrace)
	return trace
}

func (t *codexPromptCacheKeyTrace) record(source, used string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.source, t.used = source, used
	t.mu.Unlock()
}

func (t *codexPromptCacheKeyTrace) usedKey() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.used
}

// codexResolveOverloadRotatedKey maps the derived prompt-cache/session key to
// the key in effect for an eligible attempt and records both on its trace.
// Attempts without a trace keep the derived key untouched.
func codexResolveOverloadRotatedKey(ctx context.Context, source string) string {
	trace := codexPromptCacheKeyTraceFrom(ctx)
	if trace == nil || strings.TrimSpace(source) == "" {
		return source
	}
	effective := globalCodexOverloadKeyRotator.resolve(source)
	trace.record(source, effective)
	return effective
}

// codexOverloadKeyRotationEligible limits rotation to stateless ChatGPT-backend
// requests: downstream websocket sessions own their upstream session, API-key
// credentials do not use the ChatGPT routing, and previous_response_id chains
// must stay on the backend that holds the previous response.
func codexOverloadKeyRotationEligible(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, req cliproxyexecutor.Request) bool {
	if cfg != nil && cfg.Codex.DisableOverloadKeyRotation {
		return false
	}
	if auth == nil || codexAuthUsesAPIKey(auth) {
		return false
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return false
	}
	if strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String()) != "" {
		return false
	}
	return true
}

// isCodexServerOverloadError matches the ChatGPT backend's server_is_overloaded
// rejection, whether returned before the stream starts or delivered in-stream.
// A websocket error frame carrying retry headers is classified 503; the same
// rejection without them falls through the terminal-failure mapping as 502.
func isCodexServerOverloadError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr cliproxyexecutor.StatusError
	if !errors.As(err, &statusErr) || statusErr == nil {
		return false
	}
	message := err.Error()
	switch statusErr.StatusCode() {
	case http.StatusServiceUnavailable:
		return strings.Contains(message, "server_is_overloaded") || strings.Contains(message, "service_unavailable_error")
	case http.StatusBadGateway:
		return strings.Contains(message, "server_is_overloaded")
	default:
		return false
	}
}

// codexSessionOverloadError marks a sticky overload as request-scoped so the
// conductor neither cools the credential nor the model: the conversation has
// already been moved to a new upstream key.
type codexSessionOverloadError struct {
	err error
}

func (e codexSessionOverloadError) Error() string         { return e.err.Error() }
func (e codexSessionOverloadError) Unwrap() error         { return e.err }
func (e codexSessionOverloadError) IsRequestScoped() bool { return true }

func (e codexSessionOverloadError) StatusCode() int {
	var statusErr cliproxyexecutor.StatusError
	if errors.As(e.err, &statusErr) && statusErr != nil {
		return statusErr.StatusCode()
	}
	return http.StatusServiceUnavailable
}

func (e codexSessionOverloadError) RetryAfter() *time.Duration {
	var hinted interface{ RetryAfter() *time.Duration }
	if errors.As(e.err, &hinted) && hinted != nil {
		return hinted.RetryAfter()
	}
	return nil
}

func (e codexSessionOverloadError) Headers() http.Header {
	var withHeaders interface{ Headers() http.Header }
	if errors.As(e.err, &withHeaders) && withHeaders != nil {
		return withHeaders.Headers()
	}
	return nil
}

func shortCodexKey(key string) string {
	if len(key) > 8 {
		return key[:8]
	}
	return key
}

// observeCodexOverload rotates the conversation key after a server overload and
// reports whether the failure looks model-wide.
func observeCodexOverload(ctx context.Context, model string, trace *codexPromptCacheKeyTrace, err error, stage string) (handled bool, modelWide bool) {
	if !isCodexServerOverloadError(err) {
		return false, false
	}
	used := trace.usedKey()
	if used == "" {
		return false, false
	}
	modelWide, next := globalCodexOverloadKeyRotator.noteOverload(model, used)
	helps.LogWithRequestID(ctx).Infof("codex overload: model=%s stage=%s key=%s model_wide=%t next_key=%s", model, stage, shortCodexKey(used), modelWide, shortCodexKey(next))
	return true, modelWide
}

func codexOverloadModel(req cliproxyexecutor.Request) string {
	return thinking.ParseSuffix(req.Model).ModelName
}

// executeWithOverloadKeyRotation runs one non-streaming attempt and, after a
// sticky server overload, a single retry on the rotated key.
func executeWithOverloadKeyRotation(ctx context.Context, model string, attempt func(context.Context) (cliproxyexecutor.Response, error)) (cliproxyexecutor.Response, error) {
	trace := &codexPromptCacheKeyTrace{}
	resp, err := attempt(withCodexPromptCacheKeyTrace(ctx, trace))
	if err == nil {
		globalCodexOverloadKeyRotator.noteSuccess(model)
		return resp, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return resp, err
	}
	handled, modelWide := observeCodexOverload(ctx, model, trace, err, "response")
	if !handled || modelWide {
		return resp, err
	}
	retryTrace := &codexPromptCacheKeyTrace{}
	resp, err = attempt(withCodexPromptCacheKeyTrace(ctx, retryTrace))
	if err != nil {
		observeCodexOverload(ctx, model, retryTrace, err, "response_retry")
		return resp, err
	}
	globalCodexOverloadKeyRotator.noteSuccess(model)
	return resp, nil
}

// executeStreamWithOverloadKeyRotation retries a stream once on the rotated key
// when the overload arrives before the stream is handed back (bootstrap
// buffering). Overloads delivered in-stream cannot be replayed; they rotate the
// key for the next request and, unless model-wide, are marked request-scoped.
func executeStreamWithOverloadKeyRotation(ctx context.Context, model string, attempt func(context.Context) (*cliproxyexecutor.StreamResult, error)) (*cliproxyexecutor.StreamResult, error) {
	trace := &codexPromptCacheKeyTrace{}
	result, err := attempt(withCodexPromptCacheKeyTrace(ctx, trace))
	if err == nil {
		return relayCodexOverloadStream(ctx, model, trace, result), nil
	}
	if ctx != nil && ctx.Err() != nil {
		return result, err
	}
	handled, modelWide := observeCodexOverload(ctx, model, trace, err, "bootstrap")
	if !handled || modelWide {
		return result, err
	}
	retryTrace := &codexPromptCacheKeyTrace{}
	result, err = attempt(withCodexPromptCacheKeyTrace(ctx, retryTrace))
	if err != nil {
		observeCodexOverload(ctx, model, retryTrace, err, "bootstrap_retry")
		return result, err
	}
	return relayCodexOverloadStream(ctx, model, retryTrace, result), nil
}

func relayCodexOverloadStream(ctx context.Context, model string, trace *codexPromptCacheKeyTrace, result *cliproxyexecutor.StreamResult) *cliproxyexecutor.StreamResult {
	if result == nil || result.Chunks == nil || trace.usedKey() == "" {
		return result
	}
	in := result.Chunks
	out := make(chan cliproxyexecutor.StreamChunk, cap(in))
	go func() {
		defer close(out)
		failed := false
		defer func() {
			if !failed {
				globalCodexOverloadKeyRotator.noteSuccess(model)
			}
		}()
		for chunk := range in {
			if chunk.Err != nil {
				failed = true
				if handled, modelWide := observeCodexOverload(ctx, model, trace, chunk.Err, "in_stream"); handled && !modelWide {
					chunk.Err = codexSessionOverloadError{err: chunk.Err}
				}
			}
			if ctx == nil {
				out <- chunk
				continue
			}
			select {
			case out <- chunk:
			case <-ctx.Done():
				// The consumer is gone; drain so the producer can observe the
				// cancellation and release its upstream connection.
				failed = true
				for range in {
				}
				return
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: result.Headers, Chunks: out}
}
