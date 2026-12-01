package middleware

// Fork-only (抹茶公益站): answer a 400 when an image-only model is called
// through a chat-style endpoint, instead of forwarding the request upstream.
//
// Upstreams that serve image models only on the Images API (CPA → ChatGPT,
// OpenAI itself) reject such requests with a 5xx, which the client cannot act
// on. The guard runs after TokenAuth and before Distribute, so a rejected
// request selects no channel, is not retried, is not billed and is not
// counted against any channel.

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// ErrorCodeImageModelRequiresImagesEndpoint is the stable error code clients
// can match on.
const ErrorCodeImageModelRequiresImagesEndpoint = "image_model_requires_images_endpoint"

// imageGuardChatPaths are the chat-style endpoints an image-only model cannot
// serve. The Images API paths are deliberately absent.
var imageGuardChatPaths = map[string]bool{
	"/v1/chat/completions":  true,
	"/v1/completions":       true,
	"/v1/responses":         true,
	"/v1/responses/compact": true,
	"/v1/messages":          true,
	"/pg/chat/completions":  true,
}

// imageGuardEndpointTypes reads the endpoint types the site derives for a
// model (the same data /api/pricing and /v1/models publish). Tests replace it.
var imageGuardEndpointTypes = model.GetModelSupportEndpointTypes

// IsImageOnlyModel reports whether the site's own data says the model can only
// be called through the Images API.
//
// For every default channel, new-api lists "openai" (all channels speak the
// OpenAI protocol) and, when common.IsImageGenerationModel matches, prepends
// "image-generation". For such a model the "openai" entry is that generic
// fallback, not a chat capability, so the model is image-only when:
//   - its endpoint types are known (unknown models keep the old behaviour),
//   - they include "image-generation",
//   - they include nothing besides "image-generation" and "openai" (a channel
//     that also advertises Responses, Anthropic, Gemini, … keeps the model
//     reachable by chat), and
//   - common.IsImageGenerationModel recognises the name, so a chat model whose
//     metadata merely adds an image endpoint (Gemini image models and the
//     like) is never blocked.
func IsImageOnlyModel(modelName string) bool {
	if modelName == "" || !common.IsImageGenerationModel(modelName) {
		return false
	}
	endpoints := imageGuardEndpointTypes(modelName)
	hasImage := false
	for _, endpoint := range endpoints {
		switch endpoint {
		case constant.EndpointTypeImageGeneration:
			hasImage = true
		case constant.EndpointTypeOpenAI:
		default:
			return false
		}
	}
	return hasImage
}

// ImageModelRequiresImagesEndpointMessage is the bilingual message of the 400.
func ImageModelRequiresImagesEndpointMessage(modelName string) string {
	return fmt.Sprintf("%s 是画图模型，不能用聊天接口调用，请改用 /v1/images/generations（文生图）或 /v1/images/edits（带图改图）。"+
		" %s is an image model and cannot be called through chat endpoints; use /v1/images/generations (text to image) or /v1/images/edits (edit with input images) instead.",
		modelName, modelName)
}

// ImageModelChatGuard rejects image-only models on chat-style endpoints with an
// OpenAI-style 400. Any other request, or one whose model cannot be read here,
// passes through untouched; Distribute reports body errors as before.
func ImageModelChatGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost || !imageGuardChatPaths[c.Request.URL.Path] {
			c.Next()
			return
		}
		modelName := imageGuardRequestModel(c)
		if !IsImageOnlyModel(modelName) {
			c.Next()
			return
		}
		body := gin.H{
			"error": gin.H{
				"message": common.MessageWithRequestId(ImageModelRequiresImagesEndpointMessage(modelName), c.GetString(common.RequestIdKey)),
				"type":    "invalid_request_error",
				"param":   "model",
				"code":    ErrorCodeImageModelRequiresImagesEndpoint,
			},
		}
		if c.Request.URL.Path == "/v1/messages" {
			// Anthropic clients look for a top-level "type": "error".
			body["type"] = "error"
		}
		c.AbortWithStatusJSON(http.StatusBadRequest, body)
		logger.LogWarn(c.Request.Context(), "user %d | image model %s requested on %s; answered 400 %s",
			c.GetInt("id"), modelName, c.Request.URL.Path, ErrorCodeImageModelRequiresImagesEndpoint)
	}
}

// imageGuardRequestModel reads "model" from a JSON body without consuming it.
// It returns "" when the model cannot be read; the request then goes on to
// Distribute, which reports the problem the usual way.
func imageGuardRequestModel(c *gin.Context) string {
	if !strings.HasPrefix(c.Request.Header.Get("Content-Type"), "application/json") {
		return ""
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return ""
	}
	values, err := common.ReadBodyJSONFields(storage, "model")
	if err != nil || len(values) == 0 {
		return ""
	}
	modelName, err := getJSONStringValue(values[0], "model")
	if err != nil {
		return ""
	}
	return modelName
}
