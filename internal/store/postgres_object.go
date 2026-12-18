package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"openusenet/internal/objstore"
)

// ObjectOptions attaches an S3-compatible object store to Postgres so article
// headers and bodies live in object storage instead of the local database.
type ObjectOptions struct {
	Blobs          objstore.BlobStore
	Prefix         string
	IndexBodyBytes int // optional: max UTF-8 bytes of non-binary body kept in Postgres for FTS (0 = subject/from only)
	Log            *log.Logger
}

// StorageStats summarizes where article payloads are stored.
type StorageStats struct {
	Mode             string `json:"mode"` // "postgres" or "object"
	PostgresArticles int64  `json:"postgres_articles"`
	ObjectArticles   int64  `json:"object_articles"`
	PostgresBytes    int64  `json:"postgres_bytes"`
	ObjectBytes      int64  `json:"object_bytes"`
}

// OffloadResult summarizes an on-demand migration of existing Postgres articles
// into object storage.
type OffloadResult struct {
	Moved int   `json:"moved"`
	Bytes int64 `json:"bytes"`
}

// SetObjectStore enables (or clears, when Blobs is nil) secondary object
// storage for new articles and reading/deleting offloaded articles.
func (p *Postgres) SetObjectStore(opt ObjectOptions) {
	p.blobMu.Lock()
	defer p.blobMu.Unlock()
	p.blobs = opt.Blobs
	p.blobPrefix = strings.Trim(strings.TrimSpace(opt.Prefix), "/")
	p.indexBodyBytes = opt.IndexBodyBytes
	if opt.Log != nil {
		p.blobLog = opt.Log
	}
}

func (p *Postgres) getObjectStore() (objstore.BlobStore, string, int) {
	p.blobMu.RLock()
	defer p.blobMu.RUnlock()
	return p.blobs, p.blobPrefix, p.indexBodyBytes
}

func (p *Postgres) blobSyncEnabled() bool {
	p.blobSyncMu.Lock()
	on := p.blobSync
	p.blobSyncMu.Unlock()
	return on
}

// EnableObjectStoreSync loads object storage settings from PostgreSQL (falling
// back to fallback when no row has been saved in the DB) and keeps the attached
// client fresh when settings are saved or restored by another process (e.g.
// openusenet-reader paired with openusenet).
func (p *Postgres) EnableObjectStoreSync(ctx context.Context, fallback objstore.Settings, lg *log.Logger) error {
	p.blobSyncMu.Lock()
	p.blobSync = true
	p.blobFallback = fallback.Normalize()
	p.blobSyncMu.Unlock()
	if lg != nil {
		p.blobMu.Lock()
		p.blobLog = lg
		p.blobMu.Unlock()
	}
	_, err := p.syncObjectStore(ctx, true)
	return err
}

func (p *Postgres) syncObjectStore(ctx context.Context, force bool) (bool, error) {
	p.blobSyncMu.Lock()
	defer p.blobSyncMu.Unlock()
	if !p.blobSync {
		return false, nil
	}
	if !force && p.blobLoaded && time.Since(p.blobSyncedAt) < 5*time.Second {
		return false, nil
	}
	var s objstore.Settings
	var updatedAt time.Time
	hasRow := true
	err := p.pool.QueryRow(ctx, `
		SELECT endpoint, region, bucket, prefix, access_key, secret_key, path_style, create_bucket, index_body_bytes, updated_at
		FROM object_storage_settings WHERE id=1`).Scan(
		&s.Endpoint, &s.Region, &s.Bucket, &s.Prefix, &s.AccessKey, &s.SecretKey,
		&s.PathStyle, &s.CreateBucket, &s.IndexBodyBytes, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		hasRow = false
		s = p.blobFallback
		updatedAt = time.Time{}
	} else if err != nil {
		return false, err
	}
	s = s.Normalize()
	s.CreateBucket = false
	p.blobSyncedAt = time.Now()

	if p.blobLoaded && p.blobHasRow == hasRow && p.blobUpdatedAt.Equal(updatedAt) && p.blobLoadedSet == s {
		return false, nil
	}

	p.blobMu.RLock()
	lg := p.blobLog
	p.blobMu.RUnlock()

	if !s.Configured() {
		p.SetObjectStore(ObjectOptions{Log: lg})
		p.blobHasRow = hasRow
		p.blobUpdatedAt = updatedAt
		p.blobLoadedSet = s
		p.blobLoaded = true
		return true, nil
	}
	cli, err := s.Client()
	if err != nil {
		return false, err
	}
	p.SetObjectStore(ObjectOptions{
		Blobs:          cli,
		Prefix:         s.Prefix,
		IndexBodyBytes: s.IndexBodyBytes,
		Log:            lg,
	})
	p.blobHasRow = hasRow
	p.blobUpdatedAt = updatedAt
	p.blobLoadedSet = s
	p.blobLoaded = true
	if lg != nil {
		lg.Printf("object storage synced: endpoint=%s bucket=%s", cli.Endpoint(), cli.Bucket())
	}
	return true, nil
}

func (p *Postgres) migrateObjectStorage(ctx context.Context) error {
	alters := []string{
		`ALTER TABLE articles ADD COLUMN IF NOT EXISTS object_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE articles ADD COLUMN IF NOT EXISTS path_hdr TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS object_storage_settings (
			id INT PRIMARY KEY CHECK (id = 1),
			endpoint TEXT NOT NULL DEFAULT '',
			region TEXT NOT NULL DEFAULT 'us-east-1',
			bucket TEXT NOT NULL DEFAULT '',
			prefix TEXT NOT NULL DEFAULT '',
			access_key TEXT NOT NULL DEFAULT '',
			secret_key TEXT NOT NULL DEFAULT '',
			path_style BOOLEAN NOT NULL DEFAULT true,
			create_bucket BOOLEAN NOT NULL DEFAULT true,
			index_body_bytes INT NOT NULL DEFAULT 0,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
	}
	for _, q := range alters {
		if _, err := p.pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("object storage migrate: %w", err)
		}
	}
	return nil
}

func (p *Postgres) GetObjectStorageSettings(ctx context.Context) (objstore.Settings, bool, error) {
	var s objstore.Settings
	err := p.pool.QueryRow(ctx, `
		SELECT endpoint, region, bucket, prefix, access_key, secret_key, path_style, create_bucket, index_body_bytes
		FROM object_storage_settings WHERE id=1`).Scan(
		&s.Endpoint, &s.Region, &s.Bucket, &s.Prefix, &s.AccessKey, &s.SecretKey,
		&s.PathStyle, &s.CreateBucket, &s.IndexBodyBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return objstore.Settings{}, false, nil
	}
	if err != nil {
		return objstore.Settings{}, false, err
	}
	return s.Normalize(), true, nil
}

func (p *Postgres) SaveObjectStorageSettings(ctx context.Context, s objstore.Settings) error {
	s = s.Normalize()
	if err := s.Validate(); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO object_storage_settings
			(id, endpoint, region, bucket, prefix, access_key, secret_key, path_style, create_bucket, index_body_bytes, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (id) DO UPDATE SET
			endpoint = EXCLUDED.endpoint,
			region = EXCLUDED.region,
			bucket = EXCLUDED.bucket,
			prefix = EXCLUDED.prefix,
			access_key = EXCLUDED.access_key,
			secret_key = EXCLUDED.secret_key,
			path_style = EXCLUDED.path_style,
			create_bucket = EXCLUDED.create_bucket,
			index_body_bytes = EXCLUDED.index_body_bytes,
			updated_at = now()`,
		s.Endpoint, s.Region, s.Bucket, s.Prefix, s.AccessKey, s.SecretKey,
		s.PathStyle, s.CreateBucket, s.IndexBodyBytes)
	return err
}

func (p *Postgres) hydrateArticle(ctx context.Context, a *StoredArticle, hdr, body []byte, objKey string) error {
	if objKey == "" {
		a.Headers, a.Body = string(hdr), string(body)
		return nil
	}
	if p.blobSyncEnabled() {
		blobs, _, _ := p.getObjectStore()
		_, _ = p.syncObjectStore(ctx, blobs == nil)
	}
	blobs, _, _ := p.getObjectStore()
	if blobs == nil {
		return fmt.Errorf("article %s is stored in object storage (%s) but object storage is not configured", a.MessageID, objKey)
	}
	raw, err := blobs.Get(ctx, objKey)
	if err != nil && p.blobSyncEnabled() {
		if changed, _ := p.syncObjectStore(ctx, true); changed {
			if blobs2, _, _ := p.getObjectStore(); blobs2 != nil {
				raw, err = blobs2.Get(ctx, objKey)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("fetch object %s: %w", objKey, err)
	}
	a.Headers, a.Body = objstore.DecodeArticle(raw)
	return nil
}

func (p *Postgres) deleteObjectsBestEffort(ctx context.Context, keys []string) {
	blobs, _, _ := p.getObjectStore()
	if blobs == nil || len(keys) == 0 {
		return
	}
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if err := blobs.Delete(ctx, k); err != nil && !errors.Is(err, objstore.ErrNotFound) {
			p.blobMu.RLock()
			lg := p.blobLog
			p.blobMu.RUnlock()
			if lg != nil {
				lg.Printf("object delete %s: %v", k, err)
			}
		}
	}
}

func (p *Postgres) indexedBodyText(body string, isBinary bool) string {
	blobs, _, maxBytes := p.getObjectStore()
	if blobs == nil {
		return pgText(body)
	}
	if isBinary || maxBytes <= 0 {
		return ""
	}
	s := pgText(body)
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// StorageStats reports how many articles live in Postgres vs object storage.
func (p *Postgres) StorageStats(ctx context.Context) (StorageStats, error) {
	blobs, _, _ := p.getObjectStore()
	st := StorageStats{Mode: "postgres"}
	if blobs != nil {
		st.Mode = "object"
	}
	err := p.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE object_key = ''),
			COUNT(*) FILTER (WHERE object_key <> ''),
			COALESCE(SUM(octet_length(headers) + octet_length(body) + octet_length(body_text)) FILTER (WHERE object_key = ''), 0),
			COALESCE(SUM(bytes) FILTER (WHERE object_key <> ''), 0)
		FROM articles`).Scan(&st.PostgresArticles, &st.ObjectArticles, &st.PostgresBytes, &st.ObjectBytes)
	return st, err
}

// OffloadToObjectStorage moves existing Postgres-stored articles into object
// storage and clears their headers/body bytes from PostgreSQL. Run VACUUM FULL
// articles afterward to reclaim local disk space.
func (p *Postgres) OffloadToObjectStorage(ctx context.Context, limit int) (OffloadResult, error) {
	var res OffloadResult
	blobs, blobPrefix, _ := p.getObjectStore()
	if blobs == nil {
		return res, errors.New("object storage is not configured")
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, message_id, headers, body, stored_at, is_binary
		FROM articles
		WHERE object_key = ''
		ORDER BY id
		LIMIT $1`, limit)
	if err != nil {
		return res, err
	}
	type row struct {
		id       int64
		msgid    string
		hdr      []byte
		body     []byte
		storedAt time.Time
		isBin    bool
	}
	var batch []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.msgid, &r.hdr, &r.body, &r.storedAt, &r.isBin); err != nil {
			rows.Close()
			return res, err
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	for _, r := range batch {
		key := objstore.KeyForMessageID(blobPrefix, r.msgid, r.storedAt)
		raw := objstore.EncodeArticle(string(r.hdr), string(r.body))
		if err := blobs.Put(ctx, key, raw, "message/news"); err != nil {
			return res, fmt.Errorf("offload %s: %w", r.msgid, err)
		}
		pathHdr := pgText(pathFromHeaders(string(r.hdr)))
		bodyText := p.indexedBodyText(string(r.body), r.isBin)
		tag, err := p.pool.Exec(ctx, `
			UPDATE articles
			SET object_key = $1,
			    path_hdr = CASE WHEN path_hdr = '' THEN $2 ELSE path_hdr END,
			    headers = ''::bytea,
			    body = ''::bytea,
			    body_text = $3
			WHERE id = $4 AND object_key = ''`, key, pathHdr, bodyText, r.id)
		if err != nil {
			p.deleteObjectsBestEffort(ctx, []string{key})
			return res, fmt.Errorf("update offloaded %s: %w", r.msgid, err)
		}
		if tag.RowsAffected() > 0 {
			res.Moved++
			res.Bytes += int64(len(raw))
		}
	}
	return res, nil
}
