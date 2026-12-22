package auth

import (
	"context"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accesspolicy"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

type upstreamScopeContextKey struct{}

// upstreamScope limits one request to the credentials of a single upstream. The
// zero value stands for the shared pool.
type upstreamScope struct {
	target    string
	denied    bool
	isolation internalconfig.UpstreamIsolation
}

func (m *Manager) resolveUpstreamScope(ctx context.Context) upstreamScope {
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	// The key's upstreams and the credential owners must come from one snapshot.
	target, ok := accesspolicy.ForRequest(&cfg.SDKConfig, ctx).Upstream()
	return upstreamScope{target: target, denied: !ok, isolation: cfg.UpstreamIsolation()}
}

// withUpstreamScope fixes the upstream of a request for all of its attempts.
func (m *Manager) withUpstreamScope(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(upstreamScopeContextKey{}).(upstreamScope); ok {
		return ctx
	}
	return context.WithValue(ctx, upstreamScopeContextKey{}, m.resolveUpstreamScope(ctx))
}

// upstreamScopeFromContext refuses every credential when a client request reaches
// credential selection without a scope, so a new entry point cannot fall back to
// the shared pool unnoticed.
func upstreamScopeFromContext(ctx context.Context) upstreamScope {
	if ctx == nil {
		return upstreamScope{}
	}
	if scope, ok := ctx.Value(upstreamScopeContextKey{}).(upstreamScope); ok {
		return scope
	}
	return upstreamScope{denied: accesspolicy.Principal(ctx) != "" || accesspolicy.Route(ctx) != ""}
}

func (s upstreamScope) isolated() bool {
	return s.denied || s.target != "" && s.target != internalconfig.DefaultUpstreamID
}

func (s upstreamScope) allows(auth *Auth) bool {
	if auth == nil || s.denied {
		return false
	}
	target := s.target
	if target == "" {
		target = internalconfig.DefaultUpstreamID
	}
	fromConfig := auth.AuthSourceKind() == AuthSourceConfig
	return s.isolation.Owner(fromConfig, authAttribute(auth, AttributeUpstreamID)) == target
}

// authorizeUpstream checks a credential right before it is attached to a request.
func (m *Manager) authorizeUpstream(ctx context.Context, auth *Auth) error {
	if !m.resolveUpstreamScope(ctx).allows(auth) {
		return accesspolicy.DeniedError{Upstream: true}
	}
	return nil
}

// authorizeHomeUpstream refuses isolated upstreams while Home dispatches
// credentials, because a dispatch does not say which upstream owns them.
func authorizeHomeUpstream(ctx context.Context) error {
	if upstreamScopeFromContext(ctx).isolated() {
		return accesspolicy.DeniedError{Upstream: true}
	}
	return nil
}

// pickNextMixedWithLazyDiscovery verifies the credential chosen by any selection
// path, so one that skips the eligibility check cannot cross upstreams.
func (m *Manager) pickNextMixedWithLazyDiscovery(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	auth, executor, provider, errPick := m.discoverNextMixed(ctx, providers, routeModel, pickOpts, tried)
	if errPick == nil && auth != nil && !upstreamScopeFromContext(ctx).allows(auth) {
		log.WithField("auth_id", auth.ID).Error("credential selection returned a credential of another upstream")
		return nil, nil, "", accesspolicy.DeniedError{Upstream: true}
	}
	return auth, executor, provider, errPick
}

// UpstreamModelFilter returns a check of whether the upstream of this request
// publishes one of the given model names, or nil when every model is visible. Names
// that no local credential publishes, such as those of Home or plugins, belong to
// the shared pool. A request that may use no upstream sees every model, so that
// execution reports the denial.
func (m *Manager) UpstreamModelFilter(ctx context.Context) func(models ...string) bool {
	if m == nil {
		return nil
	}
	scope := m.resolveUpstreamScope(ctx)
	if scope.denied || !scope.isolation.Enabled() && !scope.isolated() {
		return nil
	}
	owned := make(map[string]bool)
	m.mu.RLock()
	for id, auth := range m.auths {
		if !isAuthDisabled(auth) {
			owned[id] = scope.allows(auth)
		}
	}
	m.mu.RUnlock()
	reg := registry.GetGlobalRegistry()
	return func(models ...string) bool {
		foreign := false
		for id, own := range owned {
			if !slices.ContainsFunc(models, func(model string) bool { return reg.ClientSupportsModel(id, model) }) {
				continue
			}
			if own {
				return true
			}
			foreign = true
		}
		return !foreign && !scope.isolated()
	}
}

func logUpstreamIsolation(previous, current *internalconfig.Config) {
	warnings := current.UpstreamIsolationWarnings()
	if slices.Equal(warnings, previous.UpstreamIsolationWarnings()) {
		return
	}
	for _, warning := range warnings {
		log.Warn("upstream isolation: " + warning)
	}
}
