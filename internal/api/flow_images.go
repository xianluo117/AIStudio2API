package api

import (
	"cmp"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

func (s *server) flowImageAllowed(r *http.Request) bool {
	return s.config.FlowImages != nil && s.flowKeyAllowed(r)
}

func (s *server) flowKeyAllowed(r *http.Request) bool {
	key := aistudio.APIKeyFromContext(r.Context())
	if key == "" || requestedAccount(r) != "" {
		return false
	}
	for _, allowed := range apiKeys(s.config.FlowAPIKeys) {
		if subtle.ConstantTimeCompare([]byte(key), []byte(allowed)) == 1 {
			return true
		}
	}
	return false
}

func flowImageModelObject() map[string]any {
	return map[string]any{
		"id": flow2api.PublicModel, "object": "model", "owned_by": "flow2api", "created": 0,
		"name": "Flow · Nano Banana 2.1", "description": "Requires the Google Flow backend; use /v1/images/generations.",
	}
}

func (s *server) writeFlowImage(w http.ResponseWriter, r *http.Request, request openAIImageRequest) {
	if !s.flowImageAllowed(r) {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", "Flow image model is unavailable for this request")
		return
	}
	if strings.TrimSpace(request.Prompt) == "" || request.N < 0 || request.N > 1 || request.Stream {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "Flow requires a prompt and supports only non-streaming n=1")
		return
	}
	if request.ResponseFormat != "" && request.ResponseFormat != "url" && request.ResponseFormat != "b64_json" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "response_format must be url or b64_json")
		return
	}
	target, err := openAIImageSize(request.Size)
	if err != nil || target.X > 2048 || target.Y > 2048 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "Flow size must be auto or WIDTHxHEIGHT, with each dimension at most 2048")
		return
	}
	// Current Flow2API can return a signed remote URL for upsampled images.
	// Keep this route at 1K rather than charging for a result we cannot safely deliver.
	switch strings.ToLower(strings.TrimSpace(request.Quality)) {
	case "", "auto", "low", "standard":
	default:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "Flow currently supports 1K only (quality: auto, low, or standard)")
		return
	}
	// Studio supports transparent output, but Flow's current 1K route does not.
	switch strings.ToLower(strings.TrimSpace(request.Background)) {
	case "", "auto", "opaque":
	default:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "Flow supports only auto or opaque background")
		return
	}
	config, err := openAIImageConfig(request.Size, request.Quality, "", map[string][]string{
		"image_aspect_ratios":      {"1:1", "3:4", "4:3", "9:16", "16:9"},
		"image_output_resolutions": {"1K"},
	})
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	format, compression, err := openAIImageEncoding(request.OutputFormat, request.OutputCompression)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	upstream := flow2api.ImageRequest{Prompt: request.Prompt}
	if config != nil {
		upstream.AspectRatio, upstream.ImageSize = config.AspectRatio, config.ImageSize
	}
	SetAccessLogChannel(r.Context(), "flow")
	SetAccessLogTarget(r.Context(), flow2api.PublicModel, "")
	StartAccessLog(r.Context())
	result, err := s.config.FlowImages(r.Context(), upstream)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			if errors.Is(err, flow2api.ErrInvalidImageRequest) {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "The Flow image request is invalid or too large")
			} else {
				writeOpenAIError(w, http.StatusBadGateway, "flow_upstream_error", "Flow image generation did not return a usable image")
			}
		}
		return
	}
	blob, dimensions, err := fitImage(aistudio.Blob{MIME: result.MIME, Data: result.Bytes}, target, format, compression)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "flow_upstream_error", "Flow returned an invalid image")
		return
	}
	encoded := base64.StdEncoding.EncodeToString(blob.Data)
	item := map[string]any{"b64_json": encoded}
	if request.ResponseFormat == "url" {
		item = map[string]any{"url": "data:" + blob.MIME + ";base64," + encoded}
	}
	body := map[string]any{
		"created": time.Now().Unix(), "data": []map[string]any{item}, "background": "opaque",
		"output_format": strings.TrimPrefix(format, "image/"), "size": fmt.Sprintf("%dx%d", dimensions.X, dimensions.Y),
		"quality": openAIImageQuality(request.Quality, config, dimensions),
	}
	if identifier := cmp.Or(request.SafetyIdentifier, request.User); identifier != "" {
		body["safety_identifier"] = identifier
	}
	writeJSON(w, http.StatusOK, officialOrder("openai", body))
}
