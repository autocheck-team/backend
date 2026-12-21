package recommendation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	v1 "github.com/autocheck-team/backend/pkg/api/autocheck/v1"
)

func TestLocalE5(t *testing.T) {
	f := setup(t)
	f.svc.model = provider(t, func(w http.ResponseWriter, _ *http.Request) { t.Error("unexpected external call"); w.WriteHeader(500) })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.URL.Path != "/embed" {
			t.Error("unexpected credentials or route")
		}
		if n == 3 {
			w.WriteHeader(503)
			return
		}
		var input struct {
			Inputs   []string
			Truncate bool
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || !input.Truncate {
			t.Error("invalid request")
		}
		var vectors [][]float64
		for _, txt := range input.Inputs {
			if n == 1 && !strings.HasPrefix(txt, "passage: ") || n == 2 && txt != "query: графы" {
				t.Error("wrong prefix")
			}
			v := make([]float64, 384)
			if strings.Contains(strings.ToLower(txt), "граф") {
				v[0] = 1
			} else {
				v[1] = 1
			}
			vectors = append(vectors, v)
		}
		encode(t, w, vectors)
	}))
	defer server.Close()
	f.svc.cfg.LocalE5URL = server.URL + "/embed"
	if err := f.svc.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	req := &v1.RecommendProblemsRequest{Goal: "графы", Limit: 1}
	result := f.recommend(t, req)
	if result.IsTextFallback || result.Explanation != "" || len(result.Recommendations) != 1 || result.Recommendations[0].ProblemId != f.graph.String() {
		t.Fatal("local ranking failed")
	}
	if !f.recommend(t, req).IsTextFallback || calls.Load() != 3 {
		t.Fatal("expected text fallback without retries")
	}
}
