package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

func TestPeriodicFlowCreditsSnapshotAndStaleWrite(t *testing.T) {
	const id = "flow@example.com"
	var responseStatus atomic.Int32
	responseStatus.Store(http.StatusBadGateway)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/login":
			fmt.Fprint(w, `{"success":true,"token":"admin-session"}`)
		case "/api/tokens/credits-verified":
			w.WriteHeader(int(responseStatus.Load()))
			fmt.Fprint(w, `{"success":true,"token":{"id":7,"email":"flow@example.com","credits":0}}`)
		case "/api/admin/logout":
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sidecar.Close()
	client, err := flow2api.New(sidecar.URL, "business-key", "admin", "password")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	flow := &flowBackend{client: client, origin: "sidecar"}
	registry := newRequestRegistry()
	registry.flow = flow
	defer registry.close()
	pool := aistudio.NewAccountPool([]*aistudio.Account{{ID: id, Directory: dir}}, 1)
	admin := &runtimeAdmin{pool: pool, flow: flow}
	manager := &runtimeManager{current: &runtimeGeneration{admin: admin}, requests: registry, flow: flow}
	oldCredits := 11
	state := flowConnection{Status: "connected", Credits: &oldCredits}
	if err := flow.writeConnection(dir, state); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	manager.refreshFlowCredits(ctx)
	old, _ := flow.readConnection(dir)
	if old.Credits == nil || *old.Credits != oldCredits || old.CreditsCheckedAt != nil {
		t.Fatalf("failed refresh overwrote successful snapshot: %+v", old)
	}
	responseStatus.Store(http.StatusOK)
	manager.refreshFlowCredits(ctx)
	rows := adminAccountsSnapshot(pool, nil, flow)
	if len(rows) != 1 || rows[0].FlowCredits == nil || *rows[0].FlowCredits != 0 || rows[0].FlowCreditsCheckedAt == nil {
		t.Fatalf("successful zero refresh was not published in snapshot: %+v", rows)
	}
	fresh, _ := flow.readConnection(dir)
	if fresh.ID != 7 {
		t.Fatalf("legacy state not bound: %+v", fresh)
	}
	pending := manager.flowCreditsTargets()[0]
	now := time.Now().UTC()
	state.ID, state.CreditsCheckedAt = 9, &now
	if err := flow.writeConnection(dir, state); err != nil {
		t.Fatal(err)
	}
	if changed, err := flow.commitCredits(pending, 7, 0); err != nil || changed {
		t.Fatalf("old response replaced reconnected state: changed=%v, err=%v", changed, err)
	}
}
