package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accesspolicy"
	codexlive "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/live"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

const forcedModelContextKey = "forcedModel"

// errForcedModelNotAllowed marks requests whose model the policy cannot set.
var errForcedModelNotAllowed = errors.New("not available to an API key with a forced model")

// forcedModelRoutes says how each route that takes a body selects its model. A
// key with a force-model policy may only use the routes listed here, so a new
// endpoint stays closed to it until it is classified.
var forcedModelRoutes = map[string]func(c *gin.Context, model string) error{
	"/v1/chat/completions":                 forceBodyModel,
	"/v1/completions":                      forceBodyModel,
	"/v1/messages":                         forceBodyModel,
	"/v1/messages/count_tokens":            forceBodyModel,
	"/v1/responses":                        forceBodyModel,
	"/v1/responses/compact":                forceBodyModel,
	"/backend-api/codex/responses":         forceBodyModel,
	"/backend-api/codex/responses/compact": forceBodyModel,
	"/v1/alpha/search":                     forceBodyModel,
	"/backend-api/codex/alpha/search":      forceBodyModel,
	"/v1/decisions":                        forceBodyModel,
	"/v1/images/generations":               forceBodyModel,
	"/v1/images/edits":                     forceBodyModel,
	"/v1/videos":                           forceBodyModel,
	"/v1/videos/generations":               forceBodyModel,
	"/v1/videos/edits":                     forceBodyModel,
	"/v1/videos/extensions":                forceBodyModel,
	"/openai/v1/videos":                    forceBodyModel,
	"/v1/audio/speech":                     forceBodyModel,
	"/v1/tts":                              forceBodyModel,

	"/v1beta/interactions":   forceInteractionsModel,
	"/v1beta/models/*action": forceGeminiPathModel,

	"/v1/live":                    forceRealtimeCallModel,
	"/v1/realtime":                forceRealtimeCallModel,
	"/v1/realtime/calls":          forceRealtimeCallModel,
	"/v1/realtime/client_secrets": forceClientSecretModel,
	"/v1/realtime/sessions":       forceLegacySessionModel,

	// These select no model.
	"/v1/files":                                allowWithoutModel,
	"/v1/realtime/transcription_sessions":      allowWithoutModel,
	"/v1/realtime/translations":                allowWithoutModel,
	"/v1/realtime/translations/client_secrets": allowWithoutModel,
	"/v1/realtime/calls/:call_id/hangup":       allowWithoutModel,
	"/v1/realtime/calls/:call_id/accept":       allowWithoutModel,
	"/v1/realtime/calls/:call_id/reject":       allowWithoutModel,
	"/v1/realtime/calls/:call_id/refer":        allowWithoutModel,
}

// accessModelOverrideMiddleware rewrites the model selected by clients with a
// force-model policy after access authentication has identified the key, and
// refuses requests it cannot rewrite. Responses WebSocket turns carry their own
// model; the handler rewrites them as they are read.
func (s *Server) accessModelOverrideMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		forcedModel := s.forcedModelForRequest(c)
		if forcedModel == "" || c.Request == nil {
			c.Next()
			return
		}

		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodDelete:
			if isDirectRealtimeRequest(c.Request) && !usesRealtimeClientSecret(c) {
				query := c.Request.URL.Query()
				query.Set("model", forcedModel)
				c.Request.URL.RawQuery = query.Encode()
				c.Set(forcedModelContextKey, forcedModel)
			}
			c.Next()
			return
		}

		errForce := errForcedModelNotAllowed
		if force, ok := forcedModelRoutes[c.FullPath()]; ok {
			errForce = force(c, forcedModel)
		}
		if errForce != nil {
			status := clienterror.HTTPStatusFromErrorOr(errForce, http.StatusBadRequest)
			if errors.Is(errForce, errForcedModelNotAllowed) {
				status = http.StatusForbidden
			}
			c.AbortWithStatusJSON(status, handlers.ErrorResponse{Error: handlers.ErrorDetail{
				Message: "Cannot apply the forced model of this API key: " + errForce.Error(),
				Type:    "invalid_request_error",
				Code:    accesspolicy.ForceModelErrorCode,
			}})
			return
		}
		c.Set(forcedModelContextKey, forcedModel)
		c.Next()
	}
}

func allowWithoutModel(*gin.Context, string) error { return nil }

func forceBodyModel(c *gin.Context, model string) error {
	return rewriteForcedBody(c, model, accesspolicy.ForceModel)
}

// forceInteractionsModel refuses agents, which run on a model of their own.
func forceInteractionsModel(c *gin.Context, model string) error {
	return rewriteForcedBody(c, model, func(body []byte, model string) ([]byte, error) {
		if ojson.GetBytes(body, "agent").Exists() {
			return nil, errForcedModelNotAllowed
		}
		return accesspolicy.ForceModel(body, model)
	})
}

// forceGeminiPathModel replaces the model in /v1beta/models/{model}:{method}.
func forceGeminiPathModel(c *gin.Context, model string) error {
	action := c.Param("action")
	colon := strings.LastIndex(action, ":")
	if colon < 0 {
		return errForcedModelNotAllowed
	}
	forced := "/" + model + action[colon:]
	c.Request.URL.Path = strings.TrimSuffix(c.Request.URL.Path, action) + forced
	c.Request.URL.RawPath = ""
	for i := range c.Params {
		if c.Params[i].Key == "action" {
			c.Params[i].Value = forced
		}
	}
	return rewriteForcedBody(c, model, func(body []byte, model string) ([]byte, error) {
		forced, errForce := accesspolicy.ForceModel(body, model)
		if errForce == nil && !ojson.GetBytes(body, "model").Exists() {
			// Gemini bodies normally name no model; do not add one.
			return body, nil
		}
		return forced, errForce
	})
}

// forceRealtimeCallModel leaves calls made with a client secret alone: the
// session of the secret, forced when it was issued, replaces the one sent.
func forceRealtimeCallModel(c *gin.Context, model string) error {
	if usesRealtimeClientSecret(c) {
		return nil
	}
	return rewriteForcedBody(c, model, accesspolicy.ForceSessionModel)
}

func forceClientSecretModel(c *gin.Context, model string) error {
	return rewriteForcedBody(c, model, func(body []byte, model string) ([]byte, error) {
		return accesspolicy.ForceSessionModel(emptyBodyAsObject(body), model)
	})
}

func forceLegacySessionModel(c *gin.Context, model string) error {
	return rewriteForcedBody(c, model, func(body []byte, model string) ([]byte, error) {
		return accesspolicy.ForceModel(emptyBodyAsObject(body), model)
	})
}

// emptyBodyAsObject spells out the omitted body that the Realtime session
// endpoints accept as "use the defaults".
func emptyBodyAsObject(body []byte) []byte {
	if len(bytes.TrimSpace(body)) == 0 {
		return []byte(`{}`)
	}
	return body
}

// rewriteForcedBody decodes the body the way the handlers do, including their
// size limit, and replaces it with the rewritten plaintext JSON.
func rewriteForcedBody(c *gin.Context, model string, rewrite func([]byte, string) ([]byte, error)) error {
	if c.Request.Body == nil {
		c.Request.Body = http.NoBody
	}
	source := c.Request.Body
	body, errRead := handlers.ReadRequestBody(c)
	_ = source.Close()
	if errRead != nil {
		return errRead
	}
	body, errRewrite := rewrite(body, model)
	if errRewrite != nil {
		return errRewrite
	}
	resetRequestBody(c.Request, body)
	return nil
}

func usesRealtimeClientSecret(c *gin.Context) bool {
	_, ok := c.Get(codexlive.ClientSecretSessionContextKey)
	return ok
}

func isDirectRealtimeRequest(request *http.Request) bool {
	if request == nil || request.URL == nil || request.Method != http.MethodGet || request.URL.Path != "/v1/realtime" {
		return false
	}
	return strings.TrimSpace(request.URL.Query().Get("call_id")) == ""
}

func (s *Server) forcedModelForRequest(c *gin.Context) string {
	cfg := s.getConfig()
	if cfg == nil || c == nil {
		return ""
	}
	return accesspolicy.ForcedModel(&cfg.SDKConfig, c.GetString("userApiKey"))
}

// resetRequestBody installs a plaintext JSON body. The headers must describe
// it, because some handlers choose a parser by Content-Type.
func resetRequestBody(request *http.Request, body []byte) {
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	request.TransferEncoding = nil
	request.Header.Del("Content-Encoding")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Content-Length", strconv.Itoa(len(body)))
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}
