package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"openusenet/internal/config"
	"openusenet/internal/objstore"
	"openusenet/internal/store"
)

func objectSettingsFromConfig(c config.ObjectStorage) objstore.Settings {
	return objstore.Settings{
		Endpoint:       c.Endpoint,
		Region:         c.Region,
		Bucket:         c.Bucket,
		Prefix:         c.Prefix,
		AccessKey:      c.AccessKey,
		SecretKey:      c.SecretKey,
		PathStyle:      c.UsePathStyle(),
		CreateBucket:   c.ShouldCreateBucket(),
		IndexBodyBytes: c.IndexBodyBytes,
	}.Normalize()
}

func (p *Portal) effectiveObjectStorage(ctx context.Context) (objstore.Settings, bool, error) {
	saved, ok, err := p.st.GetObjectStorageSettings(ctx)
	if err != nil {
		return objstore.Settings{}, false, err
	}
	if ok {
		return saved.Normalize(), true, nil
	}
	return objectSettingsFromConfig(p.cfg.Storage.Object), false, nil
}

// applyLiveObjectStorage attaches the effective S3 client to the live Postgres
// store and, when ensureBucket is true, verifies/creates the bucket. Even if
// EnsureBucket fails (e.g. during a config restore before S3 networking is up),
// the client is still attached so subsequent requests work once reachable.
func (p *Portal) applyLiveObjectStorage(ctx context.Context, ensureBucket bool) error {
	s, _, err := p.effectiveObjectStorage(ctx)
	if err != nil {
		return err
	}
	pg, isPG := p.st.(*store.Postgres)
	if !s.Configured() {
		if isPG {
			pg.SetObjectStore(store.ObjectOptions{Log: p.log})
		}
		return nil
	}
	cli, err := s.Client()
	if err != nil {
		return err
	}
	if isPG {
		pg.SetObjectStore(store.ObjectOptions{
			Blobs:          cli,
			Prefix:         s.Prefix,
			IndexBodyBytes: s.IndexBodyBytes,
			Log:            p.log,
		})
	}
	if ensureBucket {
		return cli.EnsureBucket(ctx)
	}
	return nil
}

func (p *Portal) storageView(ctx context.Context) (map[string]any, error) {
	s, saved, err := p.effectiveObjectStorage(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"endpoint":         s.Endpoint,
		"region":           s.Region,
		"bucket":           s.Bucket,
		"prefix":           s.Prefix,
		"access_key":       s.AccessKey,
		"secret_key_set":   s.SecretKey != "",
		"path_style":       s.PathStyle,
		"create_bucket":    s.CreateBucket,
		"index_body_bytes": s.IndexBodyBytes,
		"configured":       s.Configured(),
		"saved":            saved,
	}, nil
}

func (p *Portal) storageAPI(w http.ResponseWriter, r *http.Request, _ store.User) {
	switch r.Method {
	case http.MethodGet:
		view, err := p.storageView(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	case http.MethodPut:
		var in struct {
			Endpoint       string `json:"endpoint"`
			Region         string `json:"region"`
			Bucket         string `json:"bucket"`
			Prefix         string `json:"prefix"`
			AccessKey      string `json:"access_key"`
			SecretKey      string `json:"secret_key"`
			ClearSecret    bool   `json:"clear_secret"`
			PathStyle      bool   `json:"path_style"`
			CreateBucket   bool   `json:"create_bucket"`
			IndexBodyBytes int    `json:"index_body_bytes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		prev, _, err := p.effectiveObjectStorage(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		disabling := strings.TrimSpace(in.Endpoint) == "" && strings.TrimSpace(in.Bucket) == ""
		next := objstore.Settings{
			Endpoint:       in.Endpoint,
			Region:         in.Region,
			Bucket:         in.Bucket,
			Prefix:         in.Prefix,
			AccessKey:      in.AccessKey,
			SecretKey:      in.SecretKey,
			PathStyle:      in.PathStyle,
			CreateBucket:   in.CreateBucket,
			IndexBodyBytes: in.IndexBodyBytes,
		}
		if disabling {
			next.Region = ""
			next.Prefix = ""
			next.AccessKey = ""
			next.SecretKey = ""
		} else if next.SecretKey == "" && !in.ClearSecret {
			next.SecretKey = prev.SecretKey
		}
		next = next.Normalize()
		if err := next.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		var cli *objstore.S3Client
		if next.Configured() {
			cli, err = next.Client()
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if err := cli.EnsureBucket(r.Context()); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
		}
		if err := p.st.SaveObjectStorageSettings(r.Context(), next); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if pg, ok := p.st.(*store.Postgres); ok {
			if cli != nil {
				pg.SetObjectStore(store.ObjectOptions{
					Blobs:          cli,
					Prefix:         next.Prefix,
					IndexBodyBytes: next.IndexBodyBytes,
					Log:            p.log,
				})
			} else {
				pg.SetObjectStore(store.ObjectOptions{Log: p.log})
			}
		}
		view, err := p.storageView(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *Portal) storageTest(w http.ResponseWriter, r *http.Request, _ store.User) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s, _, err := p.effectiveObjectStorage(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if !s.Configured() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "object storage is not configured"})
		return
	}
	cli, err := s.Client()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := cli.EnsureBucket(r.Context()); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": "connected", "bucket": cli.Bucket()})
}
