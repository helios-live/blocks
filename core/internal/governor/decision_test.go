package governor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDecisionJudgeDecide(t *testing.T) {
	cases := []struct {
		name    string
		key     string
		status  int
		choice  string
		probs   map[string]float64
		want    Verdict
		wantErr bool
	}{
		{"allow sure", "k", 200, "allow", map[string]float64{"allow": 0.9, "ask": 0.08, "deny": 0.02}, Allow, false},
		{"allow unsure", "k", 200, "allow", map[string]float64{"allow": 0.5, "ask": 0.3, "deny": 0.2}, Ask, false},
		{"deny", "k", 200, "deny", map[string]float64{"allow": 0.05, "ask": 0.15, "deny": 0.8}, Deny, false},
		{"ask", "k", 200, "ask", map[string]float64{"allow": 0.2, "ask": 0.7, "deny": 0.1}, Ask, false},
		{"http 500", "k", 500, "", nil, "", true},
		{"missing key", "", 200, "allow", map[string]float64{"allow": 0.9}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got struct {
				auth string
				body map[string]any
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got.auth = r.Header.Get("Authorization")
				json.NewDecoder(r.Body).Decode(&got.body)
				if tc.status != 200 {
					http.Error(w, "boom", tc.status)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"verdict": map[string]any{
							"type":          "choice",
							"choice":        tc.choice,
							"probabilities": tc.probs,
						},
					},
				})
			}))
			defer srv.Close()

			j := &DecisionJudge{URL: srv.URL, Key: tc.key, HTTP: srv.Client()}
			req := JudgeRequest{Tool: "js", Args: json.RawMessage(`{"code":"1+1"}`), InRoot: true, Root: "/tmp/p"}
			d, err := j.Decide(context.Background(), req)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", d)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decide: %v", err)
			}
			if d.Verdict != tc.want {
				t.Errorf("verdict = %q, want %q (reason %q)", d.Verdict, tc.want, d.Reason)
			}
			if d.Layer != "judge" {
				t.Errorf("layer = %q, want judge", d.Layer)
			}
			if got.auth != "Bearer "+tc.key {
				t.Errorf("Authorization = %q", got.auth)
			}
			if got.body["model"] != DefaultDecisionModel || DefaultDecisionModel != "typesafe/jev-1.14" {
				t.Errorf("model = %v", got.body["model"])
			}
			qs, _ := got.body["questions"].(map[string]any)
			v, _ := qs["verdict"].(map[string]any)
			if v == nil || v["type"] != "choice" {
				t.Errorf("verdict question = %v", got.body["questions"])
			}
		})
	}
}
