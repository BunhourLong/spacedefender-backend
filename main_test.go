package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStaticFilesServeOnlyTheGame(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"index.html", "js/core.js", ".git/config", "node_modules/x.js", "tests/a.mjs", "js/core.js~"} {
		path := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := staticFiles(dir)
	for path, want := range map[string]int{
		"/": 200, "/js/core.js": 200, "/.git/config": 404, "/node_modules/x.js": 404, "/tests/a.mjs": 404,
		"/js/": 404, "/js/core.js~": 404, "/js/../.git/config": 404,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
}

func TestWebTransportRequiresTheServersOwnOrigin(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://192.168.0.106:8443": true, "https://evil.example": false, "http://192.168.0.106:8443": false,
		"https://192.168.0.106:9443": false, "": false, "null": false,
	} {
		r := httptest.NewRequest(http.MethodGet, "/wt", nil)
		r.Method, r.Host = http.MethodConnect, "192.168.0.106:8443" // the :authority of an HTTP/3 CONNECT
		r.Header.Set("Origin", origin)
		if got := sameOrigin(r); got != want {
			t.Errorf("origin %q allowed = %v, want %v", origin, got, want)
		}
	}
}

func TestJoinBodiesAreCapped(t *testing.T) {
	s := newServer(config{seatGrace: 1, emptyTTL: 1, runLength: 1}, [32]byte{}, "")
	s.rooms.run = func(*room) {}
	a, _ := s.rooms.create(t0)
	big := `{"token":"` + string(make([]byte, 4096)) + `"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/rooms/"+a.Room+"/join", strings.NewReader(big))
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized join body: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/rooms/"+a.Room+"/join", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("empty join body: %d %s", rec.Code, rec.Body)
	}
}
