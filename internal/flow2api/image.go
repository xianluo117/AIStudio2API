package flow2api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	_ "golang.org/x/image/webp"
)

const (
	// PublicModel 是网关公开的、显式路由到 Flow 的模型名。
	PublicModel          = "flow-nano-banana-2.1"
	flowImageModel       = "gemini-3.1-flash-image"
	maxImageBytes        = 24 << 20
	maxChatResponseBytes = maxImageBytes*4/3 + 64<<10
	maxImagePixels       = 64 << 20
	maxReferenceImages   = 8
	maxPromptBytes       = 64 << 10
)

var (
	// ErrInvalidImageRequest 表示提示词、宽高比或内联参考图未通过本地校验。
	ErrInvalidImageRequest = errors.New("invalid Flow image request")
	cacheImagePath         = regexp.MustCompile(`^/tmp/[a-f0-9]{32}(?:_[24][kK])?\.(?:jpeg|jpg|png|webp)$`)
)

// ImageRequest 只支持内联参考图，避免由上游抓取客户端指定的 URL。
// AspectRatio 为空时使用 1:1；ImageSize 为空时使用 1K。
type ImageRequest struct {
	Prompt      string
	AspectRatio string
	ImageSize   string
	References  []Image
}

// Image 是已限制大小并已核对格式的图片，不包含媒体链接。
type Image struct {
	Bytes []byte
	MIME  string
}

func modelForImage(aspectRatio, imageSize string) (string, error) {
	var orientation string
	switch strings.TrimSpace(aspectRatio) {
	case "", "1:1":
		orientation = "square"
	case "16:9":
		orientation = "landscape"
	case "9:16":
		orientation = "portrait"
	case "4:3":
		orientation = "four-three"
	case "3:4":
		orientation = "three-four"
	default:
		return "", fmt.Errorf("%w: unsupported aspect ratio", ErrInvalidImageRequest)
	}
	var suffix string
	switch strings.ToUpper(strings.TrimSpace(imageSize)) {
	case "", "1K":
	case "2K":
		suffix = "-2k"
	case "4K":
		suffix = "-4k"
	default:
		return "", fmt.Errorf("%w: unsupported resolution", ErrInvalidImageRequest)
	}
	return flowImageModel + "-" + orientation + suffix, nil
}

func imageMIME(data []byte) (string, bool) {
	if len(data) == 0 || len(data) > maxImageBytes {
		return "", false
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > maxImagePixels/config.Height {
		return "", false
	}
	switch format {
	case "jpeg", "png", "webp":
		return "image/" + format, true
	default:
		return "", false
	}
}

// GenerateImage 调用 Flow2API Chat，仅接受内联结果或同源私有图片缓存。
func (c *Client) GenerateImage(ctx context.Context, request ImageRequest) (Image, error) {
	prompt := strings.TrimSpace(request.Prompt)
	if prompt == "" || len(prompt) > maxPromptBytes {
		return Image{}, fmt.Errorf("%w: prompt is empty or too large", ErrInvalidImageRequest)
	}
	model, err := modelForImage(request.AspectRatio, request.ImageSize)
	if err != nil {
		return Image{}, err
	}
	if len(request.References) > maxReferenceImages {
		return Image{}, fmt.Errorf("%w: too many reference images", ErrInvalidImageRequest)
	}
	type imageURL struct {
		URL string `json:"url"`
	}
	type part struct {
		Type     string    `json:"type"`
		Text     string    `json:"text,omitempty"`
		ImageURL *imageURL `json:"image_url,omitempty"`
	}
	parts := []part{{Type: "text", Text: prompt}}
	referenceBytes := 0
	for _, reference := range request.References {
		if len(reference.Bytes) > maxImageBytes-referenceBytes {
			return Image{}, fmt.Errorf("%w: reference images are too large", ErrInvalidImageRequest)
		}
		mime, ok := imageMIME(reference.Bytes)
		if !ok || (reference.MIME != "" && !strings.EqualFold(reference.MIME, mime)) {
			return Image{}, fmt.Errorf("%w: unsupported reference image", ErrInvalidImageRequest)
		}
		referenceBytes += len(reference.Bytes)
		parts = append(parts, part{Type: "image_url", ImageURL: &imageURL{URL: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(reference.Bytes)}})
	}
	type message struct {
		Role    string `json:"role"`
		Content []part `json:"content"`
	}
	payload := struct {
		Model    string    `json:"model"`
		Messages []message `json:"messages"`
		Stream   bool      `json:"stream"`
	}{Model: model, Messages: []message{{Role: "user", Content: parts}}}
	var completion struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := c.json(ctx, http.MethodPost, "/v1/chat/completions", "image generation", c.businessKey, payload, &completion, maxChatResponseBytes); err != nil {
		return Image{}, err
	}
	if len(completion.Error) != 0 && !bytes.Equal(completion.Error, []byte("null")) {
		return Image{}, errors.New("Flow2API image generation failed")
	}
	if len(completion.Choices) != 1 || completion.Choices[0].FinishReason != "stop" {
		return Image{}, errors.New("Flow2API image generation did not return a completed image")
	}
	content := strings.TrimSpace(completion.Choices[0].Message.Content)
	target, wrapped := strings.CutPrefix(content, "![Generated Image](")
	target, closed := strings.CutSuffix(target, ")")
	if !wrapped || !closed || target == "" || strings.ContainsAny(target, "()\r\n\t ") {
		return Image{}, errors.New("invalid Flow2API image response")
	}
	return c.readImage(ctx, target)
}

func (c *Client) readImage(ctx context.Context, target string) (Image, error) {
	if raw, inline := strings.CutPrefix(target, "data:"); inline {
		encoding, encoded, ok := strings.Cut(raw, ",")
		declared, b64 := strings.CutSuffix(encoding, ";base64")
		if !ok || !b64 || len(encoded) > base64.StdEncoding.EncodedLen(maxImageBytes) {
			return Image{}, errors.New("invalid Flow2API inline image")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(encoded)
		mime, valid := imageMIME(data)
		if err != nil || !valid || declared != mime {
			return Image{}, errors.New("invalid Flow2API inline image")
		}
		return Image{Bytes: data, MIME: mime}, nil
	}
	cacheURL, err := url.Parse(target)
	if err != nil || cacheURL.User != nil || cacheURL.Opaque != "" || cacheURL.RawQuery != "" || cacheURL.ForceQuery || cacheURL.Fragment != "" || cacheURL.RawPath != "" ||
		(cacheURL.IsAbs() || cacheURL.Host != "") && (cacheURL.Scheme != c.base.Scheme || !strings.EqualFold(cacheURL.Host, c.base.Host)) {
		return Image{}, errors.New("Flow2API returned an untrusted image origin; enable private Flow2API image caching")
	}
	path, ok := strings.CutPrefix(cacheURL.Path, c.base.Path)
	if !ok || !cacheImagePath.MatchString(path) {
		return Image{}, errors.New("Flow2API returned an untrusted image path; enable private Flow2API image caching")
	}
	// 目标从已配置地址重建，不使用响应中的 authority；缓存请求不带凭据。
	mediaCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := c.request(mediaCtx, http.MethodGet, c.endpoint(path), "image cache", "", nil, maxImageBytes)
	if err != nil {
		return Image{}, err
	}
	mime, valid := imageMIME(data)
	if !valid {
		return Image{}, errors.New("invalid Flow2API cached image")
	}
	return Image{Bytes: data, MIME: mime}, nil
}
