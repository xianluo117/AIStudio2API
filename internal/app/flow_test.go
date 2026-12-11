package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

func TestFlowConnectionStateIsIndependent(t *testing.T) {
	const id = "studio@example.com"
	const browserSecret = "fake-browser-secret"
	const snapshot = `[{"name":"OSID","value":"fake-browser-secret"}]`
	var connections atomic.Int32
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/admin/login":
			_, _ = w.Write([]byte(`{"success":true,"token":"admin-session"}`))
		case "/api/tokens/connect-verified":
			connections.Add(1)
			var input map[string]string
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["expected_email"] != id || input["google_cookies"] != snapshot {
				t.Error("wrong verified connection payload")
			}
			_, _ = w.Write([]byte(`{"success":true,"token":{"id":1,"email":"studio@example.com","credits":0}}`))
		case "/api/admin/logout":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected Flow2API endpoint")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sidecar.Close()
	client, err := flow2api.New(sidecar.URL, "business-key", "admin", "admin-password")
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	studioFile := filepath.Join(directory, "studio.json")
	if err := os.WriteFile(studioFile, []byte("studio-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	account := &aistudio.Account{ID: id, Directory: directory}
	admin := &runtimeAdmin{flow: &flowBackend{client: client, origin: "test-sidecar"}, pool: aistudio.NewAccountPool([]*aistudio.Account{account}, 1)}
	admin.accountCommit = func() (*runtimeAdmin, func()) { return admin, func() {} }
	ctx := context.Background()
	if disabled := admin.flowConnect(false, func() string { return id }); disabled != nil {
		t.Fatal("Flow was enabled without opt-in")
	}
	connect := admin.flowConnect(true, func() string { return id })
	if err := connect(ctx, "other@example.com", []byte(snapshot)); err == nil || connections.Load() != 0 {
		t.Fatal("Flow received cookies for an account that was not saved in Studio")
	}
	if err := connect(ctx, id, []byte(snapshot)); err != nil || connections.Load() != 1 {
		t.Fatalf("verified connection failed: %v", err)
	}
	status := admin.withFlow(api.AdminAccount{ID: id})
	if status.FlowStatus != "connected" || status.FlowCredits == nil || *status.FlowCredits != 0 {
		t.Fatalf("wrong connected status: %#v", status)
	}
	snapshotAccounts := adminAccountsSnapshot(admin.pool, nil, admin.flow)
	if len(snapshotAccounts) != 1 || snapshotAccounts[0].FlowStatus != "connected" || snapshotAccounts[0].FlowCredits == nil || *snapshotAccounts[0].FlowCredits != 0 {
		t.Fatalf("shared account snapshot lost Flow status: %#v", snapshotAccounts)
	}
	state, err := os.ReadFile(filepath.Join(directory, flowConnectionFile))
	if err != nil || strings.Contains(string(state), browserSecret) {
		t.Fatal("Flow metadata missing or contained a browser credential")
	}
	admin.finishFlowLogin(id, true, flow2api.ErrIdentityMismatch)
	status = admin.withFlow(api.AdminAccount{ID: id})
	studio, err := os.ReadFile(studioFile)
	if err != nil || string(studio) != "studio-session" || status.FlowStatus != "pending" || status.FlowMessage == "" {
		t.Fatal("Flow failure did not preserve Studio and expose independent pending status")
	}
}
