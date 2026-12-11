package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

type flowTestCatalog struct{ aistudio.Service }

func (flowTestCatalog) Models(context.Context) ([]aistudio.Model, error) {
	return nil, errors.New("studio unavailable")
}

func TestFlowDiscoveryWithoutStudio(t *testing.T) {
	handler := NewHandler(flowTestCatalog{}, Config{
		APIKeys:     func() string { return "public-key" },
		FlowAPIKeys: "public-key",
		FlowImages: func(context.Context, flow2api.ImageRequest) (flow2api.Image, error) {
			t.Fatal("a catalog read must not generate images")
			return flow2api.Image{}, nil
		},
	})
	for _, path := range []string{"/v1/models", "/v1/models/" + flow2api.PublicModel} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer public-key")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), flow2api.PublicModel) {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

func TestFlowImageRoute(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	calls := 0
	backend := func(_ context.Context, request flow2api.ImageRequest) (flow2api.Image, error) {
		calls++
		if request.Prompt != "a blue flower" {
			t.Fatalf("unexpected request: %#v", request)
		}
		return flow2api.Image{Bytes: encoded.Bytes(), MIME: "image/png"}, nil
	}
	body := `{"model":"flow-nano-banana-2.1","prompt":"a blue flower","output_format":"png"}`
	for _, tc := range []struct {
		name, key, account, body string
		on                       bool
		status                   int
	}{
		{"authorized", "flow-user", "", body, true, http.StatusOK},
		{"not allowed", "studio-user", "", body, true, http.StatusNotFound},
		{"no key", "", "", body, true, http.StatusUnauthorized},
		{"disabled", "flow-user", "", body, false, http.StatusNotFound},
		{"account selection", "flow-user", "user@example.com", body, true, http.StatusNotFound},
		{"no streaming", "flow-user", "", strings.TrimSuffix(body, "}") + `,"stream":true}`, true, http.StatusBadRequest},
		{"no transparent background", "flow-user", "", strings.TrimSuffix(body, "}") + `,"background":"transparent"}`, true, http.StatusBadRequest},
		{"no 2K generation", "flow-user", "", strings.TrimSuffix(body, "}") + `,"quality":"medium"}`, true, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				APIKeyState: func() (string, map[string][]string) { return "studio-user,flow-user", nil },
				FlowAPIKeys: "flow-user",
			}
			if tc.on {
				cfg.FlowImages = backend
			}
			handler := NewHandler(nil, cfg)
			r := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+tc.key)
			r.Header.Set("X-AIStudio-Account", tc.account)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d; want %d; body = %s", w.Code, tc.status, w.Body.String())
			}
			if tc.status == http.StatusOK {
				var result struct {
					Data []struct {
						Image []byte `json:"b64_json"`
					} `json:"data"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Data) != 1 || !bytes.Equal(result.Data[0].Image, encoded.Bytes()) {
					t.Fatalf("invalid image response: %v %s", err, w.Body.String())
				}
			}
		})
	}
	if calls != 1 {
		t.Fatalf("backend called %d times, want 1", calls)
	}
}
