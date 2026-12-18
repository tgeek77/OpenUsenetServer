package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openusenet/internal/config"
	"openusenet/internal/reader"
	"openusenet/internal/store"
)

func TestServerWithoutReader(t *testing.T) {
	st := store.NewMemory()
	ctx := context.Background()
	if err := st.EnsureGroup(ctx, "local.test", "Local", "y"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Server.Hostname = "news-only"
	off := false
	cfg.Reader.Enabled = &off
	h := New(cfg, st, nil, nil, nil, nil, nil).Handler()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/setup", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	cookie := rr.Result().Cookies()[0]

	// /api/me reports reader_enabled=false.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me["reader_enabled"] != false {
		t.Fatalf("expected reader_enabled=false, got %v", me["reader_enabled"])
	}

	// /api/reader/* is disabled.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/reader/subscriptions", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled reader, got %d %s", rr.Code, rr.Body.String())
	}

	// Stats endpoints still work without the newsreader.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stats/content", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"populated_groups"`) {
		t.Fatalf("stats/content %d %s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stats/groups?q=local", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"local.test"`) {
		t.Fatalf("stats/groups %d %s", rr.Code, rr.Body.String())
	}
}

func TestServerPairedWithSeparateReaderContainer(t *testing.T) {
	st := store.NewMemory()
	ctx := context.Background()
	if err := st.EnsureGroup(ctx, "local.test", "Local", "y"); err != nil {
		t.Fatal(err)
	}

	// Start the OpenUsenetServer HTTP portal and the separate reader service as two
	// distinct HTTP servers sharing the store (mirrors two containers sharing Postgres).
	var serverHTTP *httptest.Server
	readerSvc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader.NewPaired(st, serverHTTP.URL, "news-paired", nil).Handler().ServeHTTP(w, r)
	}))
	defer readerSvc.Close()

	cfg := config.Defaults()
	cfg.Server.Hostname = "news-paired"
	cfg.Reader.URL = readerSvc.URL
	portal := New(cfg, st, nil, nil, nil, nil, nil)
	serverHTTP = httptest.NewServer(portal.Handler())
	defer serverHTTP.Close()

	cli := serverHTTP.Client()
	resp, err := cli.Post(serverHTTP.URL+"/api/setup", "application/json", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("setup %v %v", err, resp)
	}
	cookie := resp.Cookies()[0]
	_ = resp.Body.Close()

	// When reader container is up, /api/me reports reader_enabled=true.
	req, _ := http.NewRequest(http.MethodGet, serverHTTP.URL+"/api/me", nil)
	req.AddCookie(cookie)
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var me map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&me)
	_ = resp.Body.Close()
	if me["reader_enabled"] != true {
		t.Fatalf("expected reader_enabled=true, got %v", me["reader_enabled"])
	}

	// Subscribe + post flow through openusenet -> reader -> openusenet /api/post.
	req, _ = http.NewRequest(http.MethodPost, serverHTTP.URL+"/api/reader/subscriptions", bytes.NewBufferString(`{"group":"local.test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	resp, err = cli.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("subscribe %v %v", err, resp)
	}
	_ = resp.Body.Close()

	req, _ = http.NewRequest(http.MethodPost, serverHTTP.URL+"/api/reader/post", bytes.NewBufferString(`{"newsgroups":"local.test","subject":"paired post","body":"hello across containers\n"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	resp, err = cli.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("paired post %v %v", err, resp)
	}
	var posted map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&posted)
	_ = resp.Body.Close()
	if posted["message_id"] == nil {
		t.Fatalf("expected message_id, got %+v", posted)
	}

	req, _ = http.NewRequest(http.MethodGet, serverHTTP.URL+"/api/reader/groups/local.test/overview", nil)
	req.AddCookie(cookie)
	resp, err = cli.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("overview %v %v", err, resp)
	}
	var ov bytes.Buffer
	_, _ = ov.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(ov.String(), "paired post") {
		t.Fatalf("overview missing posted article: %s", ov.String())
	}

	// Stop the reader container and invalidate probe cache: /api/me hides Reader cleanly.
	readerSvc.Close()
	portal.readerProbeMu.Lock()
	portal.readerProbeAt = portal.readerProbeAt.Add(-10 * 1e9)
	portal.readerProbeMu.Unlock()

	req, _ = http.NewRequest(http.MethodGet, serverHTTP.URL+"/api/me", nil)
	req.AddCookie(cookie)
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	me = nil
	_ = json.NewDecoder(resp.Body).Decode(&me)
	_ = resp.Body.Close()
	if me["reader_enabled"] != false {
		t.Fatalf("expected reader_enabled=false after reader stopped, got %v", me["reader_enabled"])
	}
}
