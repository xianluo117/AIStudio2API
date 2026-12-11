package flow2api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCheckCreditsVerifiesBoundAccountAndPreservesZero(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      int64
		account string
		fail    bool
	}{
		{"zero", 7, `{"id":7,"email":"example@example.com","credits":0}`, false},
		{"legacy", 0, `{"id":7,"email":"example@example.com","credits":0}`, false},
		{"wrong id", 8, `{"id":7,"email":"example@example.com","credits":0}`, true},
		{"wrong email", 7, `{"id":7,"email":"other@example.com","credits":0}`, true},
		{"missing credits", 7, `{"id":7,"email":"example@example.com"}`, true},
		{"negative credits", 7, `{"id":7,"email":"example@example.com","credits":-1}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logout atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/admin/login":
					fmt.Fprint(w, `{"success":true,"token":"admin-session"}`)
				case "/api/tokens/credits-verified":
					var body struct {
						ID    *int64 `json:"id"`
						Email string `json:"expected_email"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Email != "example@example.com" || (tc.id == 0 && body.ID != nil) || (tc.id != 0 && (body.ID == nil || *body.ID != tc.id)) || r.Header.Get("Authorization") != "Bearer admin-session" || r.Method != http.MethodPost {
						t.Errorf("invalid request: %v", err)
					}
					fmt.Fprintf(w, `{"success":true,"token":%s}`, tc.account)
				case "/api/admin/logout":
					logout.Add(1)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := New(server.URL, "business", "admin", "password")
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.CheckCredits(context.Background(), tc.id, "Example@Example.com")
			if (err != nil) != tc.fail || (!tc.fail && (result.ID != 7 || result.Credits == nil || *result.Credits != 0)) || logout.Load() != 1 {
				t.Fatalf("unexpected result: %+v, error %v, logout %d", result, err, logout.Load())
			}
		})
	}
}
