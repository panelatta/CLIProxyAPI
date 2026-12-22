package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accesspolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// upstreamRouteHandler serves /u/<upstream-id>/v1/... by stripping the prefix, so
// authentication, model policies and logging see the standard path. Paths that
// isolated upstreams do not support are not forwarded.
func upstreamRouteHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/u/")
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		name, path, _ := strings.Cut(rest, "/")
		id, valid := config.NormalizeUpstreamID(name)
		path = "/" + path
		method := r.Method
		if method == http.MethodOptions {
			// A CORS preflight asks about the method that follows it.
			method = r.Header.Get("Access-Control-Request-Method")
		}
		if !valid || !accesspolicy.UpstreamEndpoint(method, path) {
			http.NotFound(w, r)
			return
		}
		target := *r.URL
		target.Path, target.RawPath = path, ""
		r = r.WithContext(accesspolicy.WithRoute(r.Context(), id))
		r.URL = &target
		next.ServeHTTP(w, r)
	})
}

// upstreamRouteMiddleware exposes the selected upstream to handlers, whose
// execution contexts carry the gin context instead of the request context.
func upstreamRouteMiddleware(c *gin.Context) {
	if id := accesspolicy.Route(c.Request.Context()); id != "" {
		c.Set(accesspolicy.UpstreamRouteKey, id)
	}
	c.Next()
}
