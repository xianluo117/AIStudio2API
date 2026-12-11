package flow2api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const videoFixturePath = "/tmp/0123456789abcdef0123456789abcdef.mp4"

// The ftyp box is enough for type sniffing; these are not playable video frames.
var videoFixtureMP4 = []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom\x00\x00\x00\x08mdat")

func videoFixtureCompletion(w http.ResponseWriter, target string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "stop",
		"message":       map[string]string{"role": "assistant", "content": "```html\n<video src='" + target + "' controls></video>\n```"},
	}}})
}

func TestVideoSelectors(t *testing.T) {
	for _, tc := range []struct{ size, seconds, model string }{
		{"", "", "veo-3.1-fast-8s-portrait"},
		{"1280x720", "4", "veo-3.1-fast-4s-landscape"},
		{"1280x720", "6", "veo-3.1-fast-6s-landscape"},
		{"1280x720", "8", "veo-3.1-fast-8s-landscape"},
		{"720x1280", "4", "veo-3.1-fast-4s-portrait"},
		{"720x1280", "6", "veo-3.1-fast-6s-portrait"},
		{" 720X1280 ", " 8 ", "veo-3.1-fast-8s-portrait"},
	} {
		request := VideoRequest{Prompt: "ocean", Size: tc.size, Seconds: tc.seconds}
		if err := ValidateVideoRequest(request); err != nil {
			t.Fatalf("unexpected invalid request: %v", err)
		}
		model, err := modelForVideo(request)
		if model != tc.model || err != nil {
			t.Fatalf("%+v: got %q, %v; want %q", request, model, err, tc.model)
		}
	}
}

func TestInvalidVideoNeverContactsFlow(t *testing.T) {
	var calls atomic.Int32
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer sidecar.Close()
	client, err := New(sidecar.URL, "business", "admin", "password")
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []VideoRequest{
		{Prompt: " "},
		{Prompt: strings.Repeat("x", maxPromptBytes+1)},
		{Prompt: "ocean", Size: "1920x1080"},
		{Prompt: "ocean", Size: "16:9"},
		{Prompt: "ocean", Seconds: "3"},
		{Prompt: "ocean", Seconds: "8s"},
	} {
		if validateErr := ValidateVideoRequest(request); !errors.Is(validateErr, ErrInvalidVideoRequest) {
			t.Fatalf("unexpected validation error: %v", validateErr)
		}
		if _, generateErr := client.GenerateVideo(t.Context(), request); !errors.Is(generateErr, ErrInvalidVideoRequest) {
			t.Fatalf("unexpected generation error: %v", generateErr)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("invalid requests triggered %d calls", got)
	}
}

func TestGenerateVideoSameOriginMP4(t *testing.T) {
	var posts, gets atomic.Int32
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flow/v1/chat/completions":
			posts.Add(1)
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer business" {
				t.Error("incorrect generation method or authorization")
			}
			var payload struct {
				Model    string                           `json:"model"`
				Stream   *bool                            `json:"stream"`
				Messages []struct{ Role, Content string } `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Stream == nil || *payload.Stream || payload.Model != "veo-3.1-fast-6s-landscape" || len(payload.Messages) != 1 || payload.Messages[0].Role != "user" || payload.Messages[0].Content != "an ocean" {
				t.Errorf("unexpected payload: %+v (%v)", payload, err)
			}
			// Ensure generation does not inherit the original short client timeout.
			time.Sleep(60 * time.Millisecond)
			videoFixtureCompletion(w, "http://"+r.Host+"/flow"+videoFixturePath)
		case "/flow" + videoFixturePath:
			gets.Add(1)
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
				t.Error("incorrect cache method or credentials sent to media cache")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(videoFixtureMP4)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sidecar.Close()
	client, err := New(sidecar.URL+"/flow", "business", "admin", "password")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Timeout = 30 * time.Millisecond
	data, err := client.GenerateVideo(t.Context(), VideoRequest{Prompt: " an ocean ", Size: "1280x720", Seconds: "6"})
	if err != nil || !bytes.Equal(data, videoFixtureMP4) {
		t.Fatalf("got %q, %v", data, err)
	}
	if posts.Load() != 1 || gets.Load() != 1 || client.http.Timeout != 30*time.Millisecond {
		t.Fatalf("generation posts=%d cache gets=%d original timeout=%s", posts.Load(), gets.Load(), client.http.Timeout)
	}
}

func TestGenerateVideoRejectsUnsafeOrIncompleteResult(t *testing.T) {
	const hidden = "hidden-signed-credential"
	var foreignCalls atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignCalls.Add(1)
		_, _ = w.Write(videoFixtureMP4)
	}))
	defer foreign.Close()
	for _, tc := range []struct {
		name, target, response string
		cache                  string
		wantGets               int32
	}{
		{name: "remote", target: foreign.URL + videoFixturePath},
		{name: "signed remote", target: foreign.URL + videoFixturePath + "?secret=" + hidden},
		{name: "fragment", target: videoFixturePath + "#"},
		{name: "encoded path", target: strings.Replace(videoFixturePath, "/tmp", "/%74mp", 1)},
		{name: "unhashed", target: "/tmp/not-a-hash.mp4"},
		{name: "query", target: videoFixturePath + "?secret=" + hidden},
		{name: "redirected generation", response: "generation redirect"},
		{name: "redirected cache", target: videoFixturePath, cache: "redirect", wantGets: 1},
		{name: "oversized completion", response: "oversized"},
		{name: "oversized cache", target: videoFixturePath, cache: "oversized", wantGets: 1},
		{name: "wrong media", target: videoFixturePath, cache: "invalid", wantGets: 1},
		{name: "upstream error", response: `{"error":{"message":"` + hidden + `"}}`},
		{name: "unfinished", response: `{"choices":[{"finish_reason":"length"}]}`},
		{name: "missing fence", response: `{"choices":[{"finish_reason":"stop","message":{"content":"<video src='/tmp/0123456789abcdef0123456789abcdef.mp4' controls></video>"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, gets atomic.Int32
			sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/chat/completions":
					posts.Add(1)
					switch tc.response {
					case "":
						videoFixtureCompletion(w, tc.target)
					case "generation redirect":
						http.Redirect(w, r, foreign.URL+"/"+hidden, http.StatusTemporaryRedirect)
					case "oversized":
						_, _ = io.WriteString(w, strings.Repeat(" ", maxVideoResponseBytes+1))
					default:
						_, _ = io.WriteString(w, tc.response)
					}
				case videoFixturePath:
					gets.Add(1)
					switch tc.cache {
					case "redirect":
						http.Redirect(w, r, foreign.URL+"/"+hidden, http.StatusFound)
					case "oversized":
						w.Header().Set("Content-Length", fmt.Sprint(maxVideoBytes+1))
						_, _ = w.Write(videoFixtureMP4)
					case "invalid":
						w.Header().Set("Content-Type", "video/mp4")
						_, _ = io.WriteString(w, "<html>not a video</html>")
					default:
						t.Error("unexpected cache request")
					}
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer sidecar.Close()
			client, err := New(sidecar.URL, "business", "admin", "password")
			if err != nil {
				t.Fatal(err)
			}
			if data, err := client.GenerateVideo(t.Context(), VideoRequest{Prompt: "ocean"}); err == nil || data != nil || strings.Contains(err.Error(), hidden) {
				t.Fatalf("expected sanitized rejection, got %q, %v", data, err)
			}
			if posts.Load() != 1 || gets.Load() != tc.wantGets || foreignCalls.Load() != 0 {
				t.Fatalf("generation posts=%d cache gets=%d foreign calls=%d", posts.Load(), gets.Load(), foreignCalls.Load())
			}
		})
	}
}

func TestGenerateVideoRespectsCanceledContext(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("canceled request reached the sidecar")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer sidecar.Close()
	client, err := New(sidecar.URL, "business", "admin", "password")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = client.GenerateVideo(ctx, VideoRequest{Prompt: "ocean"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled, got %v", err)
	}
}
