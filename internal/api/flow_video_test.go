package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

const flowVideoTestBody = `{"model":"flow-veo-3.1-fast","prompt":"pan across a blue lake"}`

func flowVideoRequest(t *testing.T, handler http.Handler, ctx context.Context, method, path, key, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s => %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w
}

func flowVideoTestObject(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func flowVideoWaitStatus(t *testing.T, handler http.Handler, path, status string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		result := flowVideoTestObject(t, flowVideoRequest(t, handler, t.Context(), "GET", path, "owner", "", http.StatusOK))
		if result["status"] == status {
			return result
		}
		if time.Now().After(deadline) {
			t.Fatalf("video status = %v, want %s", result["status"], status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFlowVideoTaskLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan flow2api.VideoRequest, 1)
	release := make(chan struct{})
	video := []byte("synthetic video payload")
	var calls atomic.Int32
	var studioWait atomic.Int32
	handler := NewHandler(flowTestCatalog{}, Config{
		APIKeyState: func() (string, map[string][]string) { return "owner,other,studio-only", nil },
		FlowContext: ctx, FlowAPIKeys: "owner,other",
		WaitLaunch: func(context.Context) { studioWait.Add(1) },
		FlowVideo: func(ctx context.Context, req flow2api.VideoRequest) ([]byte, error) {
			calls.Add(1)
			started <- req
			select {
			case <-release:
				return video, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	req := func(method, path, key, body string, code int) *httptest.ResponseRecorder {
		t.Helper()
		return flowVideoRequest(t, handler, t.Context(), method, path, key, body, code)
	}
	const route = "/v1/videos"
	req("POST", route, "", flowVideoTestBody, http.StatusUnauthorized)
	req("POST", route, "studio-only", flowVideoTestBody, http.StatusNotFound)
	req("POST", route, "owner", strings.TrimSuffix(flowVideoTestBody, "}")+`,"input_reference":"url"}`, http.StatusBadRequest)
	req("POST", route, "owner", strings.TrimSuffix(flowVideoTestBody, "}")+`,"size":"3840x2160"}`, http.StatusBadRequest)
	requestCtx, cancelRequest := context.WithCancel(t.Context())
	created := flowVideoTestObject(t, flowVideoRequest(t, handler, requestCtx, "POST", route, "owner", flowVideoTestBody, http.StatusOK))
	cancelRequest()
	id, ok := created["id"].(string)
	if !ok || !strings.HasPrefix(id, flowVideoIDPrefix) || created["status"] != "queued" || created["seconds"] != "8" || created["size"] != "720x1280" {
		t.Fatalf("unexpected create response %#v", created)
	}
	select {
	case input := <-started:
		if input != (flow2api.VideoRequest{Prompt: "pan across a blue lake", Size: "720x1280", Seconds: "8"}) {
			t.Fatalf("unexpected backend input %#v", input)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("backend did not start")
	}
	path := route + "/" + id
	req("GET", path, "other", "", http.StatusNotFound)
	req("GET", path+"/content", "other", "", http.StatusNotFound)
	req("DELETE", path, "other", "", http.StatusNotFound)
	req("GET", path, "", "", http.StatusUnauthorized)
	result := flowVideoTestObject(t, req("GET", path, "owner", "", http.StatusOK))
	if result["status"] != "in_progress" {
		t.Fatalf("unexpected running response %#v", result)
	}
	req("GET", path+"/content", "owner", "", http.StatusConflict)
	req("DELETE", path, "owner", "", http.StatusConflict)
	close(release)
	result = flowVideoWaitStatus(t, handler, path, "completed")
	if result["completed_at"] == nil || result["expires_at"] == nil || result["progress"] != float64(100) {
		t.Fatalf("unexpected completed response %#v", result)
	}
	content := req("GET", path+"/content?variant=video", "owner", "", http.StatusOK)
	if content.Header().Get("Content-Type") != "video/mp4" || !bytes.Equal(content.Body.Bytes(), video) {
		t.Fatal("missing MP4 response")
	}
	req("GET", path+"/content?variant=thumbnail", "owner", "", http.StatusBadRequest)
	req("DELETE", path, "owner", "", http.StatusOK)
	req("GET", path, "owner", "", http.StatusNotFound)
	if calls.Load() != 1 || studioWait.Load() != 0 {
		t.Fatalf("backend calls = %d, Studio waits = %d", calls.Load(), studioWait.Load())
	}
}

func TestFlowVideoFailedTasksAndLifecycle(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan error, flowVideoMaxActive)
	started := make(chan struct{}, flowVideoMaxActive)
	handler := NewHandler(flowTestCatalog{}, Config{
		APIKeys: func() string { return "owner" }, FlowAPIKeys: "owner", FlowContext: ctx,
		FlowVideo: func(ctx context.Context, req flow2api.VideoRequest) ([]byte, error) {
			if req.Prompt == "pan across a blue lake" {
				return nil, errors.New("sensitive backend detail")
			}
			started <- struct{}{}
			<-ctx.Done()
			stopped <- ctx.Err()
			return nil, ctx.Err()
		},
	})
	post := func(body string, code int) *httptest.ResponseRecorder {
		t.Helper()
		return flowVideoRequest(t, handler, t.Context(), "POST", "/v1/videos", "owner", body, code)
	}
	id := flowVideoTestObject(t, post(flowVideoTestBody, http.StatusOK))["id"].(string)
	result := flowVideoWaitStatus(t, handler, "/v1/videos/"+id, "failed")
	failure, _ := json.Marshal(result["error"])
	if !strings.Contains(string(failure), "video_generation_failed") || strings.Contains(string(failure), "sensitive") {
		t.Fatalf("error response was not sanitized: %s", failure)
	}
	body := strings.Replace(flowVideoTestBody, "pan across a blue lake", "cancel a mock task", 1)
	for range flowVideoMaxActive {
		post(body, http.StatusOK)
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("backend did not start")
		}
	}
	post(body, http.StatusTooManyRequests)
	stop()
	for range flowVideoMaxActive {
		select {
		case err := <-stopped:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("backend context error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("backend was not cancelled by shutdown")
		}
	}
	post(body, http.StatusServiceUnavailable)
	flowVideoRequest(t, handler, t.Context(), "GET", "/v1/videos/"+id, "owner", "", http.StatusNotFound)
}
