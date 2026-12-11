package flow2api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// PublicVideoModel is the gateway's text-to-video Flow model.
	PublicVideoModel = "flow-veo-3.1-fast"
	// Flow2API's default video generation timeout is 1500s. Leave time for its own caching.
	videoGenerationTimeout = 27 * time.Minute
	videoCacheTimeout      = 90 * time.Second
	maxVideoResponseBytes  = 1 << 20
	maxVideoBytes          = 64 << 20
)

var (
	// ErrInvalidVideoRequest means the request was rejected before contacting Flow2API.
	ErrInvalidVideoRequest = errors.New("invalid Flow video request")
	cacheVideoPath         = regexp.MustCompile(`^/tmp/[a-f0-9]{32}\.mp4$`)
)

// VideoRequest describes text-only 720p generation. Omitted Size and Seconds
// default to portrait (720x1280) and 8 seconds respectively.
type VideoRequest struct {
	Prompt  string
	Size    string
	Seconds string
}

// ValidateVideoRequest checks the supported Flow selectors without submitting a job.
func ValidateVideoRequest(request VideoRequest) error {
	_, err := modelForVideo(request)
	return err
}

func modelForVideo(request VideoRequest) (string, error) {
	if prompt := strings.TrimSpace(request.Prompt); prompt == "" || len(prompt) > maxPromptBytes {
		return "", fmt.Errorf("%w: prompt is empty or too large", ErrInvalidVideoRequest)
	}
	var portrait bool
	switch strings.ToLower(strings.TrimSpace(request.Size)) {
	case "", "720x1280":
		portrait = true
	case "1280x720":
	default:
		return "", fmt.Errorf("%w: size must be 720x1280 or 1280x720", ErrInvalidVideoRequest)
	}
	// Use the exact public selectors registered by Flow2API, not model keys or aliases.
	switch strings.TrimSpace(request.Seconds) {
	case "4":
		if portrait {
			return "veo-3.1-fast-4s-portrait", nil
		}
		return "veo-3.1-fast-4s-landscape", nil
	case "6":
		if portrait {
			return "veo-3.1-fast-6s-portrait", nil
		}
		return "veo-3.1-fast-6s-landscape", nil
	case "", "8":
		if portrait {
			return "veo-3.1-fast-8s-portrait", nil
		}
		return "veo-3.1-fast-8s-landscape", nil
	default:
		return "", fmt.Errorf("%w: seconds must be 4, 6, or 8", ErrInvalidVideoRequest)
	}
}

// GenerateVideo submits one non-streaming text request and fetches only its
// bounded, same-origin MP4 cache result. It never follows links to remote media.
func (c *Client) GenerateVideo(ctx context.Context, request VideoRequest) ([]byte, error) {
	model, err := modelForVideo(request)
	if err != nil {
		return nil, err
	}
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	payload := struct {
		Model    string    `json:"model"`
		Messages []message `json:"messages"`
		Stream   bool      `json:"stream"`
	}{Model: model, Messages: []message{{Role: "user", Content: strings.TrimSpace(request.Prompt)}}}
	var completion struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	// Share the hardened transport and redirect policy without mutating timeouts
	// for concurrent image generation or administrative requests.
	videoClient := *c
	videoHTTP := *c.http
	videoHTTP.Timeout = videoGenerationTimeout
	videoClient.http = &videoHTTP
	generationCtx, cancel := context.WithTimeout(ctx, videoGenerationTimeout)
	defer cancel()
	if err := videoClient.json(generationCtx, http.MethodPost, "/v1/chat/completions", "video generation", c.businessKey, payload, &completion, maxVideoResponseBytes); err != nil {
		return nil, err
	}
	if len(completion.Error) != 0 && !bytes.Equal(completion.Error, []byte("null")) {
		return nil, errors.New("Flow2API video generation failed")
	}
	if len(completion.Choices) != 1 || completion.Choices[0].FinishReason != "stop" {
		return nil, errors.New("Flow2API video generation did not return a completed video")
	}
	content := strings.TrimSpace(completion.Choices[0].Message.Content)
	target, wrapped := strings.CutPrefix(content, "```html\n<video src='")
	target, closed := strings.CutSuffix(target, "' controls></video>\n```")
	if !wrapped || !closed || target == "" || strings.ContainsAny(target, "'\"<>\r\n\t ") {
		return nil, errors.New("invalid Flow2API video response")
	}
	return videoClient.readVideo(ctx, target)
}

func (c *Client) readVideo(ctx context.Context, target string) ([]byte, error) {
	cacheURL, err := url.Parse(target)
	if err != nil || cacheURL.User != nil || cacheURL.Opaque != "" || cacheURL.RawQuery != "" || cacheURL.ForceQuery || strings.Contains(target, "#") || cacheURL.RawPath != "" ||
		(cacheURL.IsAbs() || cacheURL.Host != "") && (cacheURL.Scheme != c.base.Scheme || !strings.EqualFold(cacheURL.Host, c.base.Host)) {
		return nil, errors.New("Flow2API returned an untrusted video origin; enable private Flow2API video caching")
	}
	path, ok := strings.CutPrefix(cacheURL.Path, c.base.Path)
	if !ok || !cacheVideoPath.MatchString(path) {
		return nil, errors.New("Flow2API returned an untrusted video path; enable private Flow2API video caching")
	}
	// Rebuild from the configured origin; cache reads carry no credentials.
	mediaCtx, cancel := context.WithTimeout(ctx, videoCacheTimeout)
	defer cancel()
	data, err := c.request(mediaCtx, http.MethodGet, c.endpoint(path), "video cache", "", nil, maxVideoBytes)
	if err != nil {
		return nil, err
	}
	if http.DetectContentType(data) != "video/mp4" {
		return nil, errors.New("invalid Flow2API cached video: expected MP4")
	}
	return data, nil
}
