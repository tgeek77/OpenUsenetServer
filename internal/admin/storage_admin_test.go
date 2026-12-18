package admin

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openusenet/internal/auth"
	"openusenet/internal/config"
	"openusenet/internal/store"
)

func TestObjectStorageAdminAndConfigBackup(t *testing.T) {
	st := store.NewMemory()
	cfg := config.Defaults()
	cfg.Server.Hostname = "news.example"
	cfg.Storage.Object.Endpoint = "https://s3.example.org"
	cfg.Storage.Object.Bucket = "env-bucket"
	cfg.Storage.Object.AccessKey = "env-ak"
	cfg.Storage.Object.SecretKey = "env-secret"

	h := New(cfg, st, nil, nil, nil, nil, nil).Handler()

	// Setup admin
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/setup", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	adminCookie := rr.Result().Cookies()[0]

	// Admin page includes Object storage panel.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if !bytes.Contains(rr.Body.Bytes(), []byte("Object storage")) {
		t.Fatal("admin page missing Object storage panel")
	}

	// GET /api/storage falls back to config without leaking secret_key.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/storage", nil)
	req.AddCookie(adminCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || bytes.Contains(rr.Body.Bytes(), []byte("env-secret")) {
		t.Fatalf("get %d %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"bucket":"env-bucket"`) || !strings.Contains(rr.Body.String(), `"saved":false`) || !strings.Contains(rr.Body.String(), `"secret_key_set":true`) {
		t.Fatalf("unexpected fallback view: %s", rr.Body.String())
	}

	// Mock S3 server that requires bucket creation via HEAD 404 -> PUT 200.
	bucketExists := false
	failEnsure := false
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failEnsure {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodHead:
			if bucketExists {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
			return
		case http.MethodPut:
			bucketExists = true
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer s3.Close()

	// PUT /api/storage creates the bucket via EnsureBucket, saves to DB, and never leaks secret_key.
	body := `{"endpoint":"` + s3.URL + `","region":"us-east-1","bucket":"ous-bkt","prefix":"p","access_key":"ak1","secret_key":"sk-super-secret","path_style":true,"create_bucket":true,"index_body_bytes":2048}`
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/storage", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(adminCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || bytes.Contains(rr.Body.Bytes(), []byte("sk-super-secret")) {
		t.Fatalf("put %d %s", rr.Code, rr.Body.String())
	}
	if !bucketExists {
		t.Fatal("PUT /api/storage did not run EnsureBucket to create missing bucket")
	}
	if !strings.Contains(rr.Body.String(), `"saved":true`) || !strings.Contains(rr.Body.String(), `"secret_key_set":true`) {
		t.Fatalf("unexpected saved view: %s", rr.Body.String())
	}

	// Failed EnsureBucket returns 502 and leaves previously saved settings intact.
	failEnsure = true
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/storage", bytes.NewBufferString(`{"endpoint":"`+s3.URL+`","region":"us-east-1","bucket":"bad-bkt","access_key":"ak1","secret_key":"wrong","path_style":true,"create_bucket":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(adminCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on failed EnsureBucket, got %d %s", rr.Code, rr.Body.String())
	}
	failEnsure = false
	still, ok, err := st.GetObjectStorageSettings(context.Background())
	if err != nil || !ok || still.Bucket != "ous-bkt" || still.SecretKey != "sk-super-secret" {
		t.Fatalf("failed save overwrote existing settings: ok=%v %+v %v", ok, still, err)
	}

	// Saving again with blank secret_key preserves the saved secret.
	body2 := `{"endpoint":"` + s3.URL + `","region":"us-east-1","bucket":"ous-bkt","prefix":"p2","access_key":"ak1","secret_key":"","path_style":true,"create_bucket":true,"index_body_bytes":1024}`
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/storage", bytes.NewBufferString(body2))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(adminCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("put blank secret %d %s", rr.Code, rr.Body.String())
	}
	saved, ok, err := st.GetObjectStorageSettings(context.Background())
	if err != nil || !ok || saved.SecretKey != "sk-super-secret" || saved.Prefix != "p2" {
		t.Fatalf("secret not preserved: ok=%v %+v %v", ok, saved, err)
	}

	// Test connection succeeds against mock S3.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/storage/test", nil)
	req.AddCookie(adminCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"ous-bkt"`) {
		t.Fatalf("test %d %s", rr.Code, rr.Body.String())
	}

	// Export config backup and restore into a brand-new server: object storage carries over!
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/config-backup", nil)
	req.AddCookie(adminCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("backup export %d %s", rr.Code, rr.Body.String())
	}
	tarball := rr.Body.Bytes()

	st2 := store.NewMemory()
	h2 := New(config.Defaults(), st2, nil, nil, nil, nil, nil).Handler()
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/setup", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h2.ServeHTTP(rr, req)
	cookie2 := rr.Result().Cookies()[0]

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/config-backup", bytes.NewReader(tarball))
	req.AddCookie(cookie2)
	h2.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"object_storage"`) {
		t.Fatalf("backup restore %d %s", rr.Code, rr.Body.String())
	}
	restored, ok, err := st2.GetObjectStorageSettings(context.Background())
	if err != nil || !ok || restored.Bucket != "ous-bkt" || restored.SecretKey != "sk-super-secret" {
		t.Fatalf("restored object storage mismatch: ok=%v %+v %v", ok, restored, err)
	}

	// Disabling object storage (blank endpoint + bucket) also clears saved credentials.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/storage", bytes.NewBufferString(`{"endpoint":"","bucket":"","path_style":false,"create_bucket":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie2)
	h2.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("disable storage %d %s", rr.Code, rr.Body.String())
	}
	disabled, ok, err := st2.GetObjectStorageSettings(context.Background())
	if err != nil || !ok || disabled.Configured() || disabled.SecretKey != "" || disabled.AccessKey != "" {
		t.Fatalf("disabling storage left stale credentials: ok=%v %+v %v", ok, disabled, err)
	}

	// Unconfigured server defaults path_style to false.
	st3 := store.NewMemory()
	h3 := New(config.Defaults(), st3, nil, nil, nil, nil, nil).Handler()
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/setup", bytes.NewBufferString(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	h3.ServeHTTP(rr, req)
	cookie3 := rr.Result().Cookies()[0]
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/storage", nil)
	req.AddCookie(cookie3)
	h3.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"path_style":false`) {
		t.Fatalf("expected path_style:false when unconfigured, got %d %s", rr.Code, rr.Body.String())
	}

	// Non-admin user gets 403 on /api/storage.
	hash, _ := auth.HashPassword("userpass")
	_, _ = st.CreateUser(context.Background(), store.User{Username: "reader", PasswordHash: hash, Role: store.RoleUser})
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"reader","password":"userpass"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	userCookie := rr.Result().Cookies()[0]

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/storage", nil)
	req.AddCookie(userCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin, got %d", rr.Code)
	}
}
