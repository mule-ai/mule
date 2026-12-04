package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Quick chat (POST /router/ask) + 👍/👎 (confirm) round-trip, the
// proxy surface the ranch mobile app drives via mule's
// /api/v1/ask[. confirm].
func TestForgeClientAsk(t *testing.T) {
	var confirms []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/router/ask":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["content"] == "" {
				http.Error(w, "content required", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"answer":       "layad listens on 8321.",
				"profile_name": "lab",
				"lane":         "llm",
				"decision_id":  "dec-1",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/router/decision/dec-1/confirm":
			var body map[string]bool
			_ = json.NewDecoder(r.Body).Decode(&body)
			confirms = append(confirms, map[bool]string{true: "t", false: "f"}[body["correct"]])
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewForgeClient(srv.URL, "sk_forge_test")
	res, err := f.Ask(context.Background(), "what port does layad listen on?")
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if res.Answer == "" || res.ProfileName != "lab" || res.Lane != "llm" || res.DecisionID != "dec-1" {
		t.Fatalf("Ask result shape: %+v", res)
	}
	if err := f.ConfirmDecision(context.Background(), res.DecisionID, false); err != nil {
		t.Fatalf("ConfirmDecision: %v", err)
	}
	if len(confirms) != 1 || confirms[0] != "f" {
		t.Fatalf("confirms: %v", confirms)
	}
}
