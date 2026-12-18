package reader

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"openusenet/internal/auth"
	"openusenet/internal/config"
	"openusenet/internal/nntp"
	"openusenet/internal/store"
)

// startLiveNNTP runs a real RFC 3977 NNTP server on an ephemeral loopback port.
func startLiveNNTP(t *testing.T, st *store.Memory) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Server.Hostname = "remote.nntp.test"
	cfg.Server.Pathhost = "remote.nntp.test"
	cfg.Limits.ArtCutoffDays = 0
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go nntp.Serve(nntp.NewConn(c, 10*time.Second), st, nil, cfg, nil, nil, nil, nil)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(pStr)
	return h, p
}

func TestStandaloneReaderAgainstNNTP(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if err := st.EnsureGroup(ctx, "comp.lang.go", "Go language", "y"); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("nntppass")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, store.User{
		Username: "nntpuser", PasswordHash: hash, Role: store.RoleUser, CanPost: true,
	}); err != nil {
		t.Fatal(err)
	}
	host, port := startLiveNNTP(t, st)

	dir := t.TempDir()
	state, err := OpenStandaloneState(dir, ServerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	h := NewStandalone(state, "", "", nil).Handler()

	// Healthcheck reports standalone mode.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"standalone"`) {
		t.Fatalf("healthz %d %s", rr.Code, rr.Body.String())
	}

	// Standalone UI page is served at /.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "OpenUsenet Reader") {
		t.Fatalf("page %d", rr.Code)
	}

	// Configure NNTP server via /api/server and test it.
	srvBody, _ := json.Marshal(map[string]any{
		"host": host, "port": port, "tls": "plain", "username": "nntpuser", "password": "nntppass",
	})
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/server", bytes.NewReader(srvBody))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"password_set":true`) {
		t.Fatalf("save server %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "nntppass") {
		t.Fatal("password leaked in GET/PUT /api/server response")
	}

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/server/test", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("test server %d %s", rr.Code, rr.Body.String())
	}

	// Search groups via LIST ACTIVE + LIST NEWSGROUPS.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/reader/groups?q=lang", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"comp.lang.go"`) {
		t.Fatalf("groups %d %s", rr.Code, rr.Body.String())
	}

	// Subscribe and post via NNTP POST.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/reader/subscriptions", bytes.NewBufferString(`{"group":"comp.lang.go"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("subscribe %d %s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/reader/post", bytes.NewBufferString(`{"from":"Alice <alice@example.org>","newsgroups":"comp.lang.go","subject":"standalone hello","body":"posted from standalone reader"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("post %d %s", rr.Code, rr.Body.String())
	}

	// Overview + article fetch + cached search.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/reader/groups/comp.lang.go/overview", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "standalone hello") {
		t.Fatalf("overview %d %s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/reader/groups/comp.lang.go/article/1", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "posted from standalone reader") {
		t.Fatalf("article %d %s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/reader/search?q=standalone", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "standalone hello") {
		t.Fatalf("search %d %s", rr.Code, rr.Body.String())
	}

	// State persisted to disk and survives reload.
	reloaded, err := OpenStandaloneState(dir, ServerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Server().Host != host || reloaded.GetReadState("comp.lang.go") != 1 {
		t.Fatalf("reloaded state: server=%+v read=%d", reloaded.Server(), reloaded.GetReadState("comp.lang.go"))
	}
}

func TestStandaloneReaderAuthGate(t *testing.T) {
	state, err := OpenStandaloneState("", ServerConfig{Host: "news.example"})
	if err != nil {
		t.Fatal(err)
	}
	h := NewStandalone(state, "reader", "secret", nil).Handler()

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/server", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before login, got %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"reader","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("login %d %s", rr.Code, rr.Body.String())
	}
	cookie := rr.Result().Cookies()[0]

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/server", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"news.example"`) {
		t.Fatalf("server after login %d %s", rr.Code, rr.Body.String())
	}
}
