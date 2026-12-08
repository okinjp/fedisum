package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The MiAuth scope is read:account only: nothing reads mutes or blocks.
func TestPermissions(t *testing.T) {
	if p := Permissions(); len(p) != 1 || p[0] != "read:account" {
		t.Errorf("permissions: %v", p)
	}
}

// userServer is dave's home server for MiAuth checks.
type userServer struct {
	mu       sync.Mutex
	token    string
	username string
	calls    map[string]int
}

func (u *userServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls[r.URL.Path]++
	enc := json.NewEncoder(w)
	if strings.HasSuffix(r.URL.Path, "/check") {
		enc.Encode(map[string]any{"ok": true, "token": u.token, "user": map[string]any{"id": "id-" + u.username, "username": u.username}})
		return
	}
	if r.URL.Path == "/api/i" {
		enc.Encode(map[string]any{"id": "id-dave", "username": u.username})
		return
	}
	w.WriteHeader(404)
}

// cookie returns the cookie of that name set by the response, or nil.
func cookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}
