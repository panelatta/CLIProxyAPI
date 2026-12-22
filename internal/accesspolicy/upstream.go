package accesspolicy

import (
	"context"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// UpstreamRouteKey is the gin key holding the upstream named by a /u/<id> path.
const UpstreamRouteKey = "upstreamRoute"

type routeKey struct{}

// WithRoute records the upstream named by the request path.
func WithRoute(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, routeKey{}, id)
}

// Route returns the upstream named by the request path, or "".
func Route(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(routeKey{}).(string); ok {
		return id
	}
	if c, ok := ctx.Value("gin").(interface{ Get(string) (any, bool) }); ok {
		value, _ := c.Get(UpstreamRouteKey)
		id, _ := value.(string)
		return id
	}
	return ""
}

// WithRoute returns the policy for a request whose path names an upstream.
func (p Policy) WithRoute(id string) Policy {
	p.route = id
	return p
}

// Upstream returns the only upstream that may serve the request: the one named by
// the path if the key may use it, otherwise the first one the key lists. ok is
// false when the key may not use the requested upstream.
func (p Policy) Upstream() (id string, ok bool) {
	allowed := p.upstreams
	if len(allowed) == 0 {
		allowed = []string{config.DefaultUpstreamID}
	}
	id = p.route
	if id == "" {
		id = allowed[0]
	}
	_, valid := config.NormalizeUpstreamID(id)
	return id, valid && slices.Contains(allowed, id)
}

// AllowsRequest checks the endpoint before a handler runs. Isolated upstreams are
// limited to the endpoints that select a credential only through the scheduler.
func (p Policy) AllowsRequest(method, requestPath string) error {
	upstream, ok := p.Upstream()
	if !ok {
		return DeniedError{Upstream: true}
	}
	if upstream != config.DefaultUpstreamID && !UpstreamEndpoint(method, requestPath) || !p.AllowsEndpoint(requestPath) {
		return DeniedError{}
	}
	return nil
}

// UpstreamEndpoint reports whether an endpoint supports isolated upstreams. A new
// endpoint stays closed to them until it is added here.
func UpstreamEndpoint(method, requestPath string) bool {
	switch requestPath {
	case "/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions", "/v1/responses":
		return method == http.MethodPost
	case "/v1/models":
		return method == http.MethodGet
	}
	model, isModel := strings.CutPrefix(requestPath, "/v1/models/")
	return isModel && model != "" && method == http.MethodGet && path.Clean(requestPath) == requestPath
}
