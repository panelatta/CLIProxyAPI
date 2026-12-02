package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// sessionOverloadTestError mirrors the executor's in-stream server_is_overloaded
// failure: a 503 with the upstream retry hint, optionally flagged request-scoped
// once the conversation has been moved to a fresh upstream session key.
type sessionOverloadTestError struct {
	requestScoped bool
	retryAfter    time.Duration
}

func (e *sessionOverloadTestError) Error() string {
	return `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded"}}`
}
func (e *sessionOverloadTestError) StatusCode() int { return http.StatusServiceUnavailable }
func (e *sessionOverloadTestError) RetryAfter() *time.Duration {
	value := e.retryAfter
	return &value
}
func (e *sessionOverloadTestError) IsRequestScoped() bool { return e.requestScoped }

func runSessionOverloadStream(t *testing.T, requestScoped bool) (*Manager, *Auth, string) {
	t.Helper()
	executor := &claudeCancellationTestExecutor{}
	executor.streamFn = func(context.Context, *Auth) (*cliproxyexecutor.StreamResult, error) {
		chunks := make(chan cliproxyexecutor.StreamChunk, 2)
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.created\"}\n\n")}
		chunks <- cliproxyexecutor.StreamChunk{Err: &sessionOverloadTestError{requestScoped: requestScoped, retryAfter: 5 * time.Minute}}
		close(chunks)
		return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
	}
	manager, auth, model := newClaudeCancellationTestManager(t, executor, nil)
	stream, errStream := manager.ExecuteStream(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var streamErr error
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	var overload *sessionOverloadTestError
	if !errors.As(streamErr, &overload) {
		t.Fatalf("stream error = %v, want the overload delivered to the client", streamErr)
	}
	return manager, auth, model
}

func TestManagerRequestScopedSessionOverloadSkipsCooldown(t *testing.T) {
	manager, auth, model := runSessionOverloadStream(t, true)
	requireClaudeCancellationNeutral(t, manager, auth.ID, model)
}

// Control: without the request-scoped flag the same failure keeps the upstream
// retry hint as the model cooldown, which is what the rotation avoids.
func TestManagerSessionOverloadWithoutScopeStillCools(t *testing.T) {
	manager, auth, model := runSessionOverloadStream(t, false)
	current, ok := manager.GetByID(auth.ID)
	if !ok || current == nil {
		t.Fatalf("GetByID(%q) did not return auth", auth.ID)
	}
	state := current.ModelStates[model]
	cooled := (state != nil && !state.NextRetryAfter.IsZero()) || !current.NextRetryAfter.IsZero()
	if !cooled {
		t.Fatalf("unscoped overload must keep cooling: auth next=%v state=%#v", current.NextRetryAfter, state)
	}
}
