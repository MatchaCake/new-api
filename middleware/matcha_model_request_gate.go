package middleware

// Fork-only (抹茶公益站): admission checks for a model request, run right after
// the caller is authenticated and before anything reads the request body.
//
// TokenAuth calls matchaAdmitModelRequest in place of c.Next(), and the
// playground chain lists MatchaModelRequestGate right after UserAuth, so every
// model entry point (chat, completions, Responses, Messages, Gemini, images,
// audio, embeddings, rerank, tasks, video, WebSocket upgrades, plugin routes)
// passes here before the body is decompressed, parsed or tokenized and before
// any URL in it is downloaded. Read-only routes (GET listings and task
// queries) and the dashboard routes that share TokenAuth are not checked.

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

func matchaAdmitModelRequest(c *gin.Context) {
	if !isMatchaModelRequest(c) {
		c.Next()
		return
	}
	if rejectUnfundedModelRequest(c) {
		return
	}
	release, ok := acquireModelRequestSlot(c)
	if !ok {
		return
	}
	defer release()
	c.Next()
}

// MatchaModelRequestGate runs the same checks for the session-authenticated
// playground route.
func MatchaModelRequestGate() gin.HandlerFunc {
	return matchaAdmitModelRequest
}

// isMatchaModelRequest reports whether the request asks a model for work: a
// POST/PUT/PATCH or a WebSocket upgrade outside the dashboard routes and the
// Midjourney task queries.
func isMatchaModelRequest(c *gin.Context) bool {
	if c.GetString(RouteTagKey) == "old_api" || strings.Contains(matchaMidjourneyRoute(c), "/mj/task/") {
		return false
	}
	switch c.Request.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return true
	case http.MethodGet:
		return c.IsWebsocket()
	default:
		return false
	}
}

// matchaMidjourneyRoute returns the matched route template of a Midjourney
// route (/mj/... or /:mode/mj/...), or "" for any other route. Matching the
// template rather than the raw path keeps a model name containing "/mj/" in a
// Gemini path from passing for one.
func matchaMidjourneyRoute(c *gin.Context) string {
	route := c.FullPath()
	if strings.HasPrefix(route, "/mj/") || strings.HasPrefix(route, "/:mode/mj/") {
		return route
	}
	return ""
}

// isMatchaTaskSubmitPath reports whether the route answers errors as a task
// submission ({"code","message","data"}) rather than an OpenAI-style error.
func isMatchaTaskSubmitPath(path string) bool {
	return strings.HasPrefix(path, "/v1/tasks/") ||
		strings.HasPrefix(path, "/v1/video/") ||
		strings.HasPrefix(path, "/v1/videos/")
}

// abortMatchaRelayError answers in the error shape the route's own handler
// uses: Anthropic's for /v1/messages, the task shape for task submissions and
// OpenAI's otherwise, with the request id appended as the relay does.
func abortMatchaRelayError(c *gin.Context, apiErr *types.NewAPIError) {
	apiErr.SetMessage(common.MessageWithRequestId(apiErr.Error(), c.GetString(common.RequestIdKey)))
	path := c.Request.URL.Path
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"type": "error", "error": apiErr.ToClaudeError()})
	case isMatchaTaskSubmitPath(path):
		c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"code": string(apiErr.GetErrorCode()), "message": apiErr.Error(), "data": nil})
	default:
		c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
	}
}
