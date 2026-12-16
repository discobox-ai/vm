package release

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// issueFake is the part of GitHub's REST API Report uses: a repository's
// open issues and pull requests, and their comments.
type issueFake struct {
	mu       sync.Mutex
	issues   []map[string]any
	comments map[float64][]string
}

func (f *issueFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer secret" {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues":
		if r.URL.Query().Get("state") != "open" {
			http.Error(w, "want open issues", http.StatusBadRequest)
			return
		}
		// GitHub's creator filter, which Report checks again itself.
		var out []map[string]any
		for _, is := range f.issues {
			if c := r.URL.Query().Get("creator"); c == "" || is["user"].(map[string]any)["login"] == c {
				out = append(out, is)
			}
		}
		if err := json.NewEncoder(w).Encode(out); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues":
		n := float64(len(f.issues) + 1)
		is := map[string]any{"number": n, "title": in["title"], "html_url": fmt.Sprintf("https://example.test/%v", n), "user": map[string]any{"login": "github-actions[bot]"}}
		f.issues = append(f.issues, is)
		f.comments[n] = []string{in["body"]}
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(is); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
		var n float64
		if _, err := fmt.Sscanf(r.URL.Path, "/repos/o/r/issues/%v/comments", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		f.comments[n] = append(f.comments[n], in["body"])
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	default:
		http.NotFound(w, r)
	}
}

func TestAFailureThatRepeatsStaysOnOneIssue(t *testing.T) {
	ctx := context.Background()
	f := &issueFake{comments: map[float64][]string{}}
	// A pull request of the same title is no issue to comment on, nor is a
	// stranger's issue of the same title.
	f.issues = append(f.issues,
		map[string]any{"number": float64(1), "title": "Weekly failed", "html_url": "https://example.test/1", "pull_request": map[string]any{}, "user": map[string]any{"login": "github-actions[bot]"}},
		map[string]any{"number": float64(2), "title": "Weekly failed", "html_url": "https://example.test/2", "user": map[string]any{"login": "stranger"}})
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	gh := &GitHub{API: srv.URL, Token: "secret"}

	first, err := gh.Report(ctx, "o/r", "github-actions[bot]", "Weekly failed", "run 1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := gh.Report(ctx, "o/r", "github-actions[bot]", "Weekly failed", "run 2")
	if err != nil {
		t.Fatal(err)
	}
	if first != "https://example.test/3" || second != first {
		t.Fatalf("Report gave %s, then %s; want one new issue, then the same one", first, second)
	}
	if got := f.comments[2]; len(got) != 0 {
		t.Fatalf("the stranger's issue got %q", got)
	}
	if got := f.comments[3]; len(got) != 2 || got[0] != "run 1" || got[1] != "run 2" {
		t.Fatalf("the issue holds %q; want its body and one comment", got)
	}
	if _, err := gh.Report(ctx, "not a repo", "github-actions[bot]", "t", "b"); err == nil {
		t.Fatal("a name that is no repository was taken")
	}
}
