package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

const (
	flowVideoIDPrefix    = "flow_video_"
	flowVideoTimeout     = 30 * time.Minute
	flowVideoTTL         = 30 * time.Minute
	flowVideoMaxActive   = 2
	flowVideoMaxTasks    = 32
	flowVideoMaxResult   = 64 << 20
	flowVideoResultLimit = 256 << 20
	flowVideoDownloads   = 2
)

var errFlowVideoFailed = errors.New("Flow failed to generate or return the video")

type flowVideoTask struct {
	owner     [sha256.Size]byte
	operation aistudio.VideoOperation
	result    []byte
	expiry    *time.Timer
}

type flowVideoStore struct {
	lifecycle context.Context
	mu        sync.Mutex
	tasks     map[string]*flowVideoTask
	active    int
	retained  int
	downloads chan struct{}
}

func newFlowVideoStore(ctx context.Context) *flowVideoStore {
	store := &flowVideoStore{lifecycle: ctx, tasks: make(map[string]*flowVideoTask), downloads: make(chan struct{}, flowVideoDownloads)}
	context.AfterFunc(ctx, func() {
		store.mu.Lock()
		defer store.mu.Unlock()
		for _, task := range store.tasks {
			if task.expiry != nil {
				task.expiry.Stop()
			}
		}
		clear(store.tasks)
		store.retained = 0
	})
	return store
}

func (s *server) flowVideoAllowed(r *http.Request) bool {
	return s.flowVideos != nil && s.flowKeyAllowed(r)
}

func flowVideoModelObject() map[string]any {
	return map[string]any{
		"id": flow2api.PublicVideoModel, "object": "model", "owned_by": "flow2api", "created": 0,
		"name": "Flow · Veo 3.1 Fast", "description": "Text-to-video via POST /v1/videos; poll and download by ID. Not included in the Studio video list.",
	}
}

func flowVideoOwner(r *http.Request) [sha256.Size]byte {
	return sha256.Sum256([]byte(aistudio.APIKeyFromContext(r.Context())))
}

func (s *server) handleFlowVideoCreate(w http.ResponseWriter, r *http.Request, request openAIVideoRequest) {
	if !s.flowVideoAllowed(r) {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", "Flow video model is unavailable for this request")
		return
	}
	if request.InputReference != "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "Flow does not support input_reference")
		return
	}
	input := flow2api.VideoRequest{
		Prompt: strings.TrimSpace(request.Prompt),
		Size:   strings.ToLower(strings.TrimSpace(request.Size)), Seconds: strings.TrimSpace(request.Seconds),
	}
	if input.Size == "" {
		input.Size = "720x1280"
	}
	if input.Seconds == "" {
		input.Seconds = "8"
	}
	if err := flow2api.ValidateVideoRequest(input); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "Flow requires a valid text prompt, size 720x1280 or 1280x720, and seconds 4, 6 or 8")
		return
	}
	if r.Context().Err() != nil {
		return
	}
	store := s.flowVideos
	operation := aistudio.VideoOperation{
		ID: flowVideoIDPrefix + rand.Text(), Model: flow2api.PublicVideoModel, Prompt: input.Prompt,
		Size: input.Size, Seconds: input.Seconds, CreatedAt: time.Now(),
	}
	store.mu.Lock()
	if store.lifecycle.Err() != nil {
		store.mu.Unlock()
		writeOpenAIError(w, http.StatusServiceUnavailable, "flow_unavailable", "Flow video service is shutting down")
		return
	}
	// Reserve the maximum result size before dispatch so the gateway never generates
	// a billable video it lacks the capacity to retain.
	if store.active >= flowVideoMaxActive || len(store.tasks) >= flowVideoMaxTasks || store.retained+(store.active+1)*flowVideoMaxResult > flowVideoResultLimit {
		store.mu.Unlock()
		writeOpenAIError(w, http.StatusTooManyRequests, "flow_video_capacity", "Flow video task capacity reached")
		return
	}
	store.tasks[operation.ID] = &flowVideoTask{owner: flowVideoOwner(r), operation: operation}
	store.active++
	store.mu.Unlock()
	SetAccessLogChannel(r.Context(), "flow")
	SetAccessLogTarget(r.Context(), flow2api.PublicVideoModel, "")
	StartAccessLog(r.Context())
	go store.run(operation.ID, input, s.config.FlowVideo)
	writeJSON(w, http.StatusOK, officialOrder("openai", openAIVideoObject(operation)))
}

func (store *flowVideoStore) run(id string, request flow2api.VideoRequest, generate func(context.Context, flow2api.VideoRequest) ([]byte, error)) {
	ctx, cancel := context.WithTimeout(store.lifecycle, flowVideoTimeout)
	defer cancel()
	var result []byte
	err := ctx.Err()
	if err == nil {
		result, err = generate(ctx, request)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.active--
	task := store.tasks[id]
	if task == nil || store.lifecycle.Err() != nil {
		return
	}
	now := time.Now()
	task.operation.Done = true
	task.operation.CompletedAt = now.Unix()
	task.operation.ExpiresAt = now.Add(flowVideoTTL).Unix()
	if err != nil || ctx.Err() != nil || len(result) == 0 || len(result) > flowVideoMaxResult {
		task.operation.Failure = errFlowVideoFailed
	} else {
		task.operation.File = &aistudio.FileRef{}
		task.result = result
		store.retained += len(result)
	}
	task.expiry = time.AfterFunc(flowVideoTTL, func() {
		store.mu.Lock()
		defer store.mu.Unlock()
		store.remove(id)
	})
}

// remove releases a terminal task with the store mutex held.
func (store *flowVideoStore) remove(id string) {
	if task := store.tasks[id]; task != nil {
		if task.expiry != nil {
			task.expiry.Stop()
		}
		store.retained -= len(task.result)
		delete(store.tasks, id)
	}
}

func (s *server) handleFlowVideoTask(w http.ResponseWriter, r *http.Request, id, action string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !s.flowVideoAllowed(r) {
		writeOpenAIError(w, http.StatusNotFound, "video_not_found", "video not found")
		return
	}
	store := s.flowVideos
	store.mu.Lock()
	task := store.tasks[id]
	if task == nil || task.owner != flowVideoOwner(r) || store.lifecycle.Err() != nil {
		store.mu.Unlock()
		writeOpenAIError(w, http.StatusNotFound, "video_not_found", "video not found")
		return
	}
	operation := task.operation
	switch action {
	case "get":
		store.mu.Unlock()
		object := openAIVideoObject(operation)
		if !operation.Done {
			object["status"] = "in_progress"
		}
		writeJSON(w, http.StatusOK, officialOrder("openai", object))
	case "delete":
		if !operation.Done {
			store.mu.Unlock()
			writeOpenAIError(w, http.StatusConflict, "video_not_ready", "video task is still running")
			return
		}
		store.remove(id)
		store.mu.Unlock()
		writeJSON(w, http.StatusOK, officialOrder("openai", map[string]any{"id": id, "object": "video.deleted", "deleted": true}))
	case "content":
		if variant := r.URL.Query().Get("variant"); variant != "" && variant != "video" {
			store.mu.Unlock()
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "only the video variant is available")
			return
		}
		if len(task.result) == 0 {
			store.mu.Unlock()
			writeOpenAIError(w, http.StatusConflict, "video_not_ready", "video is not ready")
			return
		}
		// Bound buffers pinned by slow downloads even if a task is deleted concurrently.
		select {
		case store.downloads <- struct{}{}:
		default:
			store.mu.Unlock()
			writeOpenAIError(w, http.StatusTooManyRequests, "flow_video_capacity", "Flow video download capacity reached")
			return
		}
		result := task.result
		store.mu.Unlock()
		defer func() { <-store.downloads }()
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Disposition", `attachment; filename="video.mp4"`)
		writeMediaStream(w, r, io.NopCloser(bytes.NewReader(result)), int64(len(result)))
	default:
		store.mu.Unlock()
	}
}
