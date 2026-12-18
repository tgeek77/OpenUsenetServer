package objstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEncodeDecodeArticle(t *testing.T) {
	hdr := "Path: news.example!not-for-mail\r\nFrom: Alice <a@example.org>\r\nSubject: Hi"
	body := "line 1\r\n\r\nline 2\x00binary\xff"
	raw := EncodeArticle(hdr, body)
	gotH, gotB := DecodeArticle(raw)
	if gotH != hdr || gotB != body {
		t.Fatalf("roundtrip mismatch:\nhdr=%q want=%q\nbody=%q want=%q", gotH, hdr, gotB, body)
	}
}

func TestKeyForMessageID(t *testing.T) {
	tm := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	k1 := KeyForMessageID("prod", "<abc/123?foo@news.example>", tm)
	k2 := KeyForMessageID("prod/", "<abc/123?foo@news.example>", tm)
	if k1 != k2 {
		t.Fatalf("prefix normalization mismatch: %q vs %q", k1, k2)
	}
	if !strings.HasPrefix(k1, "prod/articles/2026/12/") || !strings.HasSuffix(k1, ".eml") {
		t.Fatalf("unexpected key format: %q", k1)
	}
}

func TestS3ClientMockLifecycleAndSigV4(t *testing.T) {
	var mu sync.Mutex
	buckets := map[string]bool{}
	objs := map[string][]byte{}
	var lastAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		lastAuth = r.Header.Get("Authorization")
		if !strings.HasPrefix(lastAuth, "AWS4-HMAC-SHA256 Credential=minioadmin/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Amz-Date") == "" || r.Header.Get("X-Amz-Content-Sha256") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		bucket, key, hasKey := strings.Cut(p, "/")
		if !hasKey || key == "" {
			switch r.Method {
			case http.MethodHead:
				if buckets[bucket] {
					w.WriteHeader(http.StatusOK)
				} else {
					w.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				buckets[bucket] = true
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		if !buckets[bucket] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objs[bucket+"/"+key] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			b, ok := objs[bucket+"/"+key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		case http.MethodDelete:
			delete(objs, bucket+"/"+key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	cli, err := NewS3(Config{
		Endpoint:     srv.URL,
		Region:       "us-east-1",
		Bucket:       "usenet-articles",
		AccessKey:    "minioadmin",
		SecretKey:    "miniosecret",
		PathStyle:    true,
		CreateBucket: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Bucket doesn't exist yet -> EnsureBucket creates it.
	if err := cli.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket create: %v", err)
	}
	// Second EnsureBucket sees 200 on HEAD.
	if err := cli.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket existing: %v", err)
	}

	key := KeyForMessageID("", "<test@example>", time.Now())
	want := EncodeArticle("Subject: Hello\r\nFrom: a@b", "body bytes")
	if err := cli.Put(ctx, key, want, "message/news"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := cli.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get mismatch: got %q want %q", got, want)
	}
	if err := cli.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := cli.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestEnsureBucketConflictOwnership(t *testing.T) {
	ctx := context.Background()

	// BucketAlreadyExists + follow-up HEAD 403 -> must fail (another account owns the bucket).
	var heads int
	srvDenied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads++
			if heads == 1 {
				w.WriteHeader(http.StatusNotFound)
			} else {
				w.WriteHeader(http.StatusForbidden)
			}
			return
		}
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`<Error><Code>BucketAlreadyExists</Code><Message>Owned by another account</Message></Error>`))
			return
		}
	}))
	defer srvDenied.Close()

	cliDenied, err := NewS3(Config{
		Endpoint: srvDenied.URL, Bucket: "taken", AccessKey: "ak", SecretKey: "sk", PathStyle: true, CreateBucket: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cliDenied.EnsureBucket(ctx); err == nil {
		t.Fatal("expected error when BucketAlreadyExists and follow-up HEAD is 403")
	}

	// BucketAlreadyExists + follow-up HEAD 200 -> succeeds (we own it).
	heads = 0
	srvOwned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads++
			if heads == 1 {
				w.WriteHeader(http.StatusNotFound)
			} else {
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`<Error><Code>BucketAlreadyExists</Code></Error>`))
			return
		}
	}))
	defer srvOwned.Close()

	cliOwned, err := NewS3(Config{
		Endpoint: srvOwned.URL, Bucket: "ours", AccessKey: "ak", SecretKey: "sk", PathStyle: true, CreateBucket: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cliOwned.EnsureBucket(ctx); err != nil {
		t.Fatalf("expected success when BucketAlreadyExists and follow-up HEAD is 200, got %v", err)
	}

	// BucketAlreadyOwnedByYou -> succeeds directly.
	srvOwnedByYou := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`<Error><Code>BucketAlreadyOwnedByYou</Code></Error>`))
			return
		}
	}))
	defer srvOwnedByYou.Close()

	cliOwnedByYou, err := NewS3(Config{
		Endpoint: srvOwnedByYou.URL, Bucket: "ours", AccessKey: "ak", SecretKey: "sk", PathStyle: true, CreateBucket: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cliOwnedByYou.EnsureBucket(ctx); err != nil {
		t.Fatalf("expected success on BucketAlreadyOwnedByYou, got %v", err)
	}
}
