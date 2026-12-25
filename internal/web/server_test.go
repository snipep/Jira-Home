package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"jira-home/internal/store"
)

func newTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.EnsureDefaultProject(); err != nil {
		t.Fatal(err)
	}
	return NewServer(st), st
}

func get(s *Server, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestPagesRender(t *testing.T) {
	s, _ := newTestServer(t)
	for _, path := range []string{
		"/board", "/backlog", "/epics-stories", "/issues", "/issues/new", "/sprints",
		"/sprints/new", "/analysis", "/search?q=x", "/settings/statuses",
		"/settings/issue-types", "/settings/workspace",
	} {
		if rec := get(s, path); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}

func TestHealth(t *testing.T) {
	s, st := newTestServer(t)
	if rec := get(s, "/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("healthy: got %d, want 200", rec.Code)
	}
	st.Close()
	if rec := get(s, "/healthz"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed database: got %d, want 503", rec.Code)
	}
}

func TestHtmxIsServedLocally(t *testing.T) {
	s, _ := newTestServer(t)
	const src = "/static/htmx-1.9.12.min.js"
	body := get(s, "/board").Body.String()
	if !strings.Contains(body, src) || strings.Contains(body, "unpkg.com") {
		t.Error("layout should load the embedded htmx, not a CDN copy")
	}
	rec := get(s, src)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "htmx") {
		t.Errorf("GET %s = %d", src, rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Errorf("unexpected content type %q", rec.Header().Get("Content-Type"))
	}
}
