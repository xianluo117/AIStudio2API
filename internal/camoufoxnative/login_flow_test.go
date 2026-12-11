package camoufoxnative

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestFlowCookieSnapshot(t *testing.T) {
	now := time.Unix(2000, 0)
	cookie := func(name, domain, path string) map[string]any {
		return map[string]any{"name": name, "domain": domain, "path": path, "value": map[string]any{"type": "string", "value": "fixture"}}
	}
	flow := cookie("__Secure-OSID", "flow.google.com", "/")
	google := cookie("SID", ".google.com", "/")
	expired := cookie("HSID", ".google.com", "/")
	expired["expiry"] = float64(now.Unix())
	partitioned := cookie("__Secure-3PSID", ".google.com", "/")
	partitioned["partitionKey"] = map[string]any{"sourceOrigin": "https://example.test"}
	items := []any{flow, google, expired, partitioned,
		cookie("OSID", "flow.google.com", "/other"),
		cookie("OSID", "aistudio.google.com", "/"),
		cookie("SID", "accounts.google.com", "/"),
		cookie("SAPISID", "google.com", "/"),
		cookie("ANALYTICS", "flow.google.com", "/"),
		cookie("OSID", "flow.google.com.example.test", "/"),
	}
	var names []string
	for _, item := range flowCookieSnapshot(items, now) {
		names = append(names, item.Name)
	}
	if want := []string{"__Secure-OSID", "SID"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("exported names = %v, want %v", names, want)
	}
	for _, snapshot := range [][]any{{flow}, {google}} {
		if got := flowCookieSnapshot(snapshot, now); len(got) != 0 {
			t.Fatal("accepted incomplete Flow cookie snapshot")
		}
	}
}

func TestIsFlowProjectsPage(t *testing.T) {
	for _, raw := range []string{flowProjectsURL, flowProjectsURL + "/", "https://flow.google.com/project/test?x=1"} {
		if !isFlowProjectsPage(raw) {
			t.Errorf("rejected Flow page %q", raw)
		}
	}
	for _, raw := range []string{
		"https://flow.google.com/login", "https://accounts.google.com/AccountChooser", "https://flow.google.com.attacker.test/projects",
		"http://flow.google.com/projects", "https://example.test@flow.google.com/projects", "https://flow.google.com/projects-other",
	} {
		if isFlowProjectsPage(raw) {
			t.Errorf("accepted non-project page %q", raw)
		}
	}
}

func TestFinishFlowLoginLeavesStudioResultIndependent(t *testing.T) {
	flowErr := errors.New("Flow connection failed")
	calls := 0
	connect := func(_ context.Context, _ LoginOptions, email string) error {
		calls++
		if email != "owner@example.test" {
			t.Fatalf("Studio email = %q", email)
		}
		return flowErr
	}
	for _, studio := range []LoginResult{{VerificationPending: true}, {VerificationError: "cannot verify"}} {
		if err := finishFlowLogin(context.Background(), LoginOptions{}, studio, connect); err == nil {
			t.Fatal("Flow login allowed before Studio verification")
		}
	}
	if calls != 0 {
		t.Fatalf("Flow login ran %d times before verification", calls)
	}
	studio := LoginResult{Email: "owner@example.test", Saved: true}
	studio.FlowError = finishFlowLogin(context.Background(), LoginOptions{}, studio, connect)
	if calls != 1 || !studio.Saved || !errors.Is(studio.FlowError, flowErr) {
		t.Fatalf("unexpected partial result: calls=%d, Studio saved=%v, Flow failed=%v", calls, studio.Saved, studio.FlowError != nil)
	}
}
