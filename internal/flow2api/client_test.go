package flow2api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	businessKey   = "private-business-key"
	adminToken    = "private-admin-session"
	adminPassword = "private-admin-password"
	cookieJSON    = `[{"name":"login","value":"private-browser-cookie","domain":".google.com"}]`
	email         = "test@example.com"
	cachePath     = "/tmp/0123456789abcdef0123456789abcdef.png"
)

func localClient(t *testing.T, host string) *Client {
	t.Helper()
	client, err := New(host, businessKey, "admin", adminPassword)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func jsonResponse(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func samplePNG(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func writeCompletion(w http.ResponseWriter, target string) {
	jsonResponse(w, map[string]any{"choices": []any{map[string]any{
		"finish_reason": "stop", "message": map[string]string{"content": "![Generated Image](" + target + ")"},
	}}})
}

func TestConnectVerifiedOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		responseEmail string
		want          error
	}{
		{"same", 200, "TEST@example.com", nil},
		{"mismatch", 200, "another@example.com", ErrIdentityMismatch},
		{"missing", 200, "", ErrIdentityMismatch},
		{"placeholder", 200, "account-123@flow.local", ErrIdentityMismatch},
		{"missing endpoint", 404, "", ErrIdentityVerificationUnavailable},
		{"rejected", 409, "", ErrIdentityMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var loginCalls, connectCalls, logoutCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.Header.Get("Cookie") != "" {
					t.Error("unexpected connection method or cookie header")
				}
				switch r.URL.Path {
				case "/api/admin/login":
					loginCalls.Add(1)
					var payload map[string]string
					if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["username"] != "admin" || payload["password"] != adminPassword || r.Header.Get("Authorization") != "" {
						t.Error("incorrect login request")
					}
					jsonResponse(w, map[string]any{"success": true, "token": adminToken})
				case connectPath:
					connectCalls.Add(1)
					var payload map[string]string
					if json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 2 || payload["expected_email"] != email || payload["google_cookies"] != cookieJSON || r.Header.Get("Authorization") != "Bearer "+adminToken {
						t.Error("incorrect verified connection request")
					}
					if tc.status != 200 {
						http.Error(w, adminPassword+businessKey+adminToken+cookieJSON, tc.status)
						return
					}
					credits := 0
					jsonResponse(w, map[string]any{"success": true, "token": Account{ID: 2, Email: tc.responseEmail, Credits: &credits}})
				case "/api/admin/logout":
					logoutCalls.Add(1)
					if r.Header.Get("Authorization") != "Bearer "+adminToken {
						t.Error("incorrect logout credential")
					}
					jsonResponse(w, map[string]bool{"success": true})
				default:
					t.Error("unexpected endpoint (must not fall back)")
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			got, err := localClient(t, server.URL).Connect(context.Background(), " TEST@example.com ", cookieJSON)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (got.ID != 2 || got.Email != email || got.Credits == nil || *got.Credits != 0) {
				t.Fatalf("unexpected account: %+v", got)
			}
			if tc.want != nil && got != (Account{}) {
				t.Error("failed verification returned an account")
			}
			if loginCalls.Load() != 1 || connectCalls.Load() != 1 || logoutCalls.Load() != 1 {
				t.Error("connection did not use one login, verified connection, and logout")
			}
		})
	}
}

func TestConnectRejectsLocalInvalidInput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid input reached HTTP mock")
	}))
	defer server.Close()
	client := localClient(t, server.URL)
	if _, err := client.Connect(context.Background(), "account-123@flow.local", cookieJSON); !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("placeholder error = %v", err)
	}
	if _, err := client.Connect(context.Background(), email, "not-json"); err == nil {
		t.Error("malformed cookie accepted")
	}
}

func TestGenerateImageInlineReferenceAndResponse(t *testing.T) {
	data := samplePNG(t)
	inline := "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+businessKey || r.Header.Get("Cookie") != "" {
			t.Error("incorrect image request")
		}
		var req struct {
			Model    string
			Stream   bool
			Messages []struct {
				Role    string
				Content []struct {
					Type     string
					Text     string
					ImageURL struct{ URL string } `json:"image_url"`
				}
			}
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Stream || req.Model != "gemini-3.1-flash-image-three-four-2k" || len(req.Messages) != 1 || req.Messages[0].Role != "user" || len(req.Messages[0].Content) != 2 {
			t.Error("incorrect image request payload")
		} else if parts := req.Messages[0].Content; parts[0].Type != "text" || parts[0].Text != "draw this" || parts[1].Type != "image_url" || parts[1].ImageURL.URL != inline {
			t.Error("incorrect image request content")
		}
		writeCompletion(w, inline)
	}))
	defer server.Close()
	got, err := localClient(t, server.URL).GenerateImage(context.Background(), ImageRequest{
		Prompt: "draw this", AspectRatio: "3:4", ImageSize: "2K", References: []Image{{Bytes: data, MIME: "image/png"}},
	})
	if err != nil || got.MIME != "image/png" || !bytes.Equal(got.Bytes, data) {
		t.Fatalf("unexpected image result or error: %v", err)
	}
}

func TestGenerateImageCachedLocationBoundaries(t *testing.T) {
	data := samplePNG(t)
	unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("media downloader contacted an unrelated origin")
	}))
	defer unrelated.Close()
	for _, tc := range []struct {
		name        string
		target      func(*http.Request) string
		wantFetch   bool
		wantSuccess bool
		redirect    bool
	}{
		{"same origin", func(r *http.Request) string { return "http://" + r.Host + cachePath }, true, true, false},
		{"relative", func(r *http.Request) string { return cachePath }, true, true, false},
		{"foreign origin", func(r *http.Request) string { return unrelated.URL + cachePath }, false, false, false},
		{"foreign path", func(r *http.Request) string { return "/api/tokens" }, false, false, false},
		{"untrusted query", func(r *http.Request) string { return cachePath + "?key=" + businessKey }, false, false, false},
		{"encoded path", func(r *http.Request) string { return "/%74mp/0123456789abcdef0123456789abcdef.png" }, false, false, false},
		{"non-prescribed name", func(r *http.Request) string { return "/tmp/sensitive.png" }, false, false, false},
		{"redirect", func(r *http.Request) string { return cachePath }, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cacheHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/chat/completions":
					writeCompletion(w, tc.target(r))
				case cachePath:
					cacheHits.Add(1)
					if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Method != http.MethodGet {
						t.Error("cache request sent unexpected credentials or method")
					}
					if tc.redirect {
						http.Redirect(w, r, unrelated.URL+cachePath, http.StatusFound)
						return
					}
					_, _ = w.Write(data)
				default:
					t.Error("unexpected media request path")
				}
			}))
			defer server.Close()
			got, err := localClient(t, server.URL).GenerateImage(context.Background(), ImageRequest{Prompt: "test"})
			if (err == nil) != tc.wantSuccess || (tc.wantSuccess && !bytes.Equal(data, got.Bytes)) {
				t.Errorf("unexpected result: %v", err)
			}
			if tc.wantFetch && cacheHits.Load() != 1 || !tc.wantFetch && cacheHits.Load() != 0 {
				t.Errorf("cache requests = %d", cacheHits.Load())
			}
			if err != nil && strings.Contains(err.Error(), businessKey) {
				t.Error("unexpected secret in error")
			}
		})
	}
}

func TestGenerateImageFailureDoesNotLeakNorRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, adminPassword+businessKey+adminToken+cookieJSON, http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := localClient(t, server.URL)
	if _, err := client.GenerateImage(context.Background(), ImageRequest{Prompt: "test", AspectRatio: "2:1"}); !errors.Is(err, ErrInvalidImageRequest) {
		t.Errorf("unexpected validation error: %v", err)
	}
	if _, err := client.GenerateImage(context.Background(), ImageRequest{Prompt: "test", References: []Image{{Bytes: []byte("not a PNG"), MIME: "image/png"}}}); !errors.Is(err, ErrInvalidImageRequest) {
		t.Errorf("unexpected reference validation error: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("input validation should not make HTTP requests")
	}
	_, err := client.GenerateImage(context.Background(), ImageRequest{Prompt: "test"})
	if err == nil || err.Error() != "Flow2API image generation returned HTTP 503" || calls.Load() != 1 {
		t.Fatal("failed request was retried or exposed unexpected data")
	}
}

func TestReadImageRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "25165825")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, err := localClient(t, server.URL).readImage(context.Background(), cachePath)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("unexpected error for too-large cache response: %v", err)
	}
}
