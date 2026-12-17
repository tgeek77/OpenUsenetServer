package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"openusenet/internal/config"
	"openusenet/internal/configbackup"
	"openusenet/internal/store"
)

func TestConfigBackupAPI(t *testing.T) {
	st := store.NewMemory()
	cfg := config.Defaults()
	cfg.Server.Hostname = "news-a"
	h := New(cfg, st, nil, nil, nil, nil, nil).Handler()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/setup", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	cookie := rr.Result().Cookies()[0]

	if _, err := st.CreatePeer(context.Background(), store.Peer{Host: "peer.example", IncomingPassword: "secret-peer", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(context.Background(), store.User{Username: "reader", PasswordHash: "hash"}); err != nil {
		t.Fatal(err)
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/config-backup", nil)
	h.ServeHTTP(rr, req)
	if rr.Code != 401 {
		t.Fatalf("anon %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/config-backup", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("export %d %s", rr.Code, rr.Body.String())
	}
	exported := append([]byte(nil), rr.Body.Bytes()...)

	empty := store.NewMemory()
	h2 := New(cfg, empty, nil, nil, nil, nil, nil).Handler()
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/setup", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h2.ServeHTTP(rr, req)
	cookie2 := rr.Result().Cookies()[0]

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "openusenet-config.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(exported); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/config-backup", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(cookie2)
	h2.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	var res configbackup.Result
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Counts["peers"] != 1 {
		t.Fatalf("%+v", res)
	}
	peers, err := empty.ListPeers(context.Background())
	if err != nil || len(peers) != 1 || peers[0].IncomingPassword != "secret-peer" {
		t.Fatalf("peers %+v %v", peers, err)
	}
	users, err := empty.ListUsers(context.Background())
	if err != nil || len(users) != 1 || users[0].Username != "admin" {
		t.Fatalf("users %+v %v", users, err)
	}
}
