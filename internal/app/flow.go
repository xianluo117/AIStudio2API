package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/flow2api"
)

// flowBackend is process-wide. Only Flow2API stores the Flow browser credential.
type flowBackend struct {
	client        *flow2api.Client
	origin        string
	keys          string
	checkInterval time.Duration
	stateMu       sync.Mutex
}

func flowBackendFromEnv() (*flowBackend, error) {
	baseURL := strings.TrimSpace(os.Getenv("FLOW2API_URL"))
	if baseURL == "" {
		return nil, nil
	}
	client, err := flow2api.New(baseURL, os.Getenv("FLOW2API_KEY"), os.Getenv("FLOW2API_ADMIN_USERNAME"), os.Getenv("FLOW2API_ADMIN_PASSWORD"))
	if err != nil {
		return nil, err
	}
	interval := 30 * time.Minute
	if value := strings.TrimSpace(os.Getenv("FLOW2API_CREDITS_INTERVAL")); value != "" {
		interval, err = time.ParseDuration(value)
		if err != nil || interval < 0 || (interval != 0 && interval < time.Minute) {
			return nil, errors.New("FLOW2API_CREDITS_INTERVAL must be 0 or a duration of at least 1m")
		}
	}
	digest := sha256.Sum256([]byte(strings.TrimRight(baseURL, "/")))
	return &flowBackend{client: client, origin: hex.EncodeToString(digest[:]), keys: os.Getenv("FLOW2API_ALLOWED_API_KEYS"), checkInterval: interval}, nil
}

const flowConnectionFile = "flow-connection.json"

type flowConnection struct {
	Origin           string     `json:"origin"`
	ID               int64      `json:"id,omitempty"`
	Credits          *int       `json:"credits,omitempty"`
	CreditsCheckedAt *time.Time `json:"credits_checked_at,omitempty"`
	Status           string     `json:"status"`
	Message          string     `json:"message,omitempty"`
}

func (admin *runtimeAdmin) withFlow(account api.AdminAccount) api.AdminAccount {
	return admin.flow.withAccount(admin.pool, account)
}

func (flow *flowBackend) withAccount(pool *aistudio.AccountPool, account api.AdminAccount) api.AdminAccount {
	if flow == nil {
		return account
	}
	stored, err := pool.Account(account.ID)
	if err != nil {
		return account
	}
	if state, raw := flow.readConnection(stored.Directory); raw != nil {
		account.FlowStatus, account.FlowCredits, account.FlowMessage = state.Status, state.Credits, state.Message
		account.FlowCreditsCheckedAt = state.CreditsCheckedAt
	}
	return account
}

func (flow *flowBackend) readConnection(directory string) (flowConnection, []byte) {
	var state flowConnection
	raw, err := os.ReadFile(filepath.Join(directory, flowConnectionFile))
	if err != nil || json.Unmarshal(raw, &state) != nil || state.Origin != flow.origin {
		return flowConnection{}, nil
	}
	return state, raw
}

func (admin *runtimeAdmin) flowConnect(enabled bool, savedID func() string) func(context.Context, string, []byte) error {
	if !enabled || admin.flow == nil {
		return nil
	}
	return func(ctx context.Context, studioEmail string, cookies []byte) error {
		id := savedID()
		if id == "" || !strings.EqualFold(strings.TrimSpace(studioEmail), id) {
			return errors.New("AI Studio account not saved")
		}
		connected, err := admin.flow.client.Connect(ctx, studioEmail, string(cookies))
		if err != nil {
			return err
		}
		state := flowConnection{Status: "connected", ID: connected.ID, Credits: connected.Credits}
		if state.Credits != nil && *state.Credits >= 0 {
			now := time.Now().UTC()
			state.CreditsCheckedAt = &now
		} else {
			state.Credits = nil
		}
		return admin.saveFlowConnection(id, state)
	}
}

// saveFlowConnection persists only status and the last observed balance, never a session or key.
func (admin *runtimeAdmin) saveFlowConnection(id string, state flowConnection) error {
	target, done := admin.accountCommit()
	defer done()
	account, err := target.pool.Account(id)
	if err != nil {
		return err
	}
	admin.flow.stateMu.Lock()
	defer admin.flow.stateMu.Unlock()
	return admin.flow.writeConnection(account.Directory, state)
}

// writeConnection is serialized by stateMu so an old balance check cannot replace a new connection.
func (flow *flowBackend) writeConnection(directory string, state flowConnection) error {
	state.Origin = flow.origin
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".flow-connection-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(directory, flowConnectionFile))
}

func (admin *runtimeAdmin) finishFlowLogin(id string, requested bool, flowErr error) {
	if id == "" || !requested || admin.flow == nil || flowErr == nil {
		return
	}
	message := "Flow connection was not completed; reconnect in the browser."
	switch {
	case errors.Is(flowErr, flow2api.ErrIdentityVerificationUnavailable):
		message = "Flow2API does not support verified connection; apply the compatibility patch."
	case errors.Is(flowErr, flow2api.ErrIdentityMismatch):
		message = "Flow could not verify the same Google account; check the browser account and the Flow2API account list."
	}
	if err := admin.saveFlowConnection(id, flowConnection{Status: "pending", Message: message}); err != nil {
		admin.requests.log("auth", "WARN", "无法保存 Flow 连接状态")
	}
}
