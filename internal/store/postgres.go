package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"openusenet/internal/article"
	"openusenet/internal/objstore"
	wmat "openusenet/internal/wildmat"
)

const schema = `
CREATE TABLE IF NOT EXISTS newsgroups (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    status CHAR(1) NOT NULL DEFAULT 'y',
    low BIGINT NOT NULL DEFAULT 0,
    high BIGINT NOT NULL DEFAULT 0,
    count BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS articles (
    id BIGSERIAL PRIMARY KEY,
    message_id TEXT NOT NULL UNIQUE,
    subject TEXT NOT NULL DEFAULT '',
    from_hdr TEXT NOT NULL DEFAULT '',
    date_hdr TEXT NOT NULL DEFAULT '',
    references_hdr TEXT NOT NULL DEFAULT '',
    bytes INT NOT NULL,
    lines INT NOT NULL,
    headers BYTEA NOT NULL,
    body BYTEA NOT NULL,
    body_text TEXT NOT NULL DEFAULT '',
    stored_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    xref TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS overview (
    group_id BIGINT NOT NULL REFERENCES newsgroups(id) ON DELETE CASCADE,
    article_num BIGINT NOT NULL,
    article_id BIGINT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    mbox_offset BIGINT,
    mbox_len BIGINT,
    PRIMARY KEY (group_id, article_num)
);

CREATE INDEX IF NOT EXISTS overview_article_idx ON overview(article_id);
CREATE INDEX IF NOT EXISTS articles_stored_idx ON articles(stored_at);

CREATE TABLE IF NOT EXISTS history (
    message_id TEXT PRIMARY KEY,
    arrived_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS users (
    id BIGSERIAL PRIMARY KEY,
    username TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT 'user',
    can_post BOOLEAN NOT NULL DEFAULT true,
    disabled BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS peers (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL DEFAULT '',
    path_token TEXT NOT NULL DEFAULT '',
    incoming_host TEXT NOT NULL DEFAULT '',
    host TEXT NOT NULL,
    port INT NOT NULL DEFAULT 119,
    patterns TEXT NOT NULL DEFAULT '*',
    distributions TEXT NOT NULL DEFAULT '',
    flags TEXT NOT NULL DEFAULT 'Tm',
    enabled BOOLEAN NOT NULL DEFAULT true,
    notes TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (host, port)
);

CREATE TABLE IF NOT EXISTS subscriptions (
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    group_name TEXT NOT NULL,
    subscribed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, group_name)
);

CREATE TABLE IF NOT EXISTS read_state (
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    group_name TEXT NOT NULL,
    last_read_num BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, group_name)
);
`

type Postgres struct {
	pool           *pgxpool.Pool
	blobMu         sync.RWMutex
	blobs          objstore.BlobStore
	blobPrefix     string
	indexBodyBytes int
	blobLog        *log.Logger

	blobSyncMu    sync.Mutex
	blobSync      bool
	blobFallback  objstore.Settings
	blobHasRow    bool
	blobUpdatedAt time.Time
	blobLoadedSet objstore.Settings
	blobLoaded    bool
	blobSyncedAt  time.Time
}

func OpenPostgres(ctx context.Context, url string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres ping: %w", err)
	}
	p := &Postgres{pool: pool}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres schema: %w", err)
	}
	if err := p.migratePeers(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateRetention(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateFeedQueue(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateArticleBytea(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateSearch(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateContentStats(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateGroupOrigin(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateUsers(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateMail(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateModerators(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := p.migrateObjectStorage(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

func (p *Postgres) migrateUsers(ctx context.Context) error {
	alters := []string{
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS email TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS must_change_password BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS session_gen INT NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS server_secrets (
			name TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS group_bans (
			pattern TEXT PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
	}
	for _, q := range alters {
		if _, err := p.pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("user migrate: %w", err)
		}
	}
	return nil
}

func (p *Postgres) migrateGroupOrigin(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, `
		ALTER TABLE newsgroups ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT 'isc'`)
	if err != nil {
		return fmt.Errorf("group origin migrate: %w", err)
	}
	return nil
}

func (p *Postgres) migratePeers(ctx context.Context) error {
	alters := []string{
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS path_token TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS incoming_host TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS patterns TEXT NOT NULL DEFAULT '*'`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS distributions TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS flags TEXT NOT NULL DEFAULT 'Tm'`,
		`UPDATE peers SET incoming_host = host WHERE incoming_host = '' OR incoming_host IS NULL`,
		`UPDATE peers SET name = split_part(host, '.', 1) WHERE name = '' OR name IS NULL`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS incoming_password TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE peers ADD COLUMN IF NOT EXISTS outgoing_password TEXT NOT NULL DEFAULT ''`,
	}
	for _, q := range alters {
		if _, err := p.pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("peer migrate: %w", err)
		}
	}
	return nil
}

func (p *Postgres) Close() error {
	p.pool.Close()
	return nil
}

func (p *Postgres) EnsureGroup(ctx context.Context, name, desc, status string) error {
	if status == "" {
		status = "y"
	}
	// Admin/config upsert: may update any row (manual override), marks origin admin
	// unless the row is already control-managed — then keep origin=control but apply status/desc.
	_, err := p.pool.Exec(ctx, `
		INSERT INTO newsgroups (name, description, status, origin)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (name) DO UPDATE SET
			description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE newsgroups.description END,
			status = EXCLUDED.status,
			origin = CASE WHEN newsgroups.origin = 'control' THEN 'control' ELSE 'local' END`,
		name, desc, status, OriginLocal)
	return err
}

func (p *Postgres) EnsureGroups(ctx context.Context, groups []Group) error {
	const batch = 200
	for i := 0; i < len(groups); i += batch {
		end := i + batch
		if end > len(groups) {
			end = len(groups)
		}
		if err := p.ensureGroupBatchISC(ctx, groups[i:end]); err != nil {
			return err
		}
	}
	return nil
}

// ensureGroupBatchISC inserts/updates ISC groups only; never clobbers control/local/admin.
func (p *Postgres) ensureGroupBatchISC(ctx context.Context, groups []Group) error {
	if len(groups) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(groups)*3)
	b.WriteString(`INSERT INTO newsgroups (name, description, status, origin) VALUES `)
	for i, g := range groups {
		if i > 0 {
			b.WriteByte(',')
		}
		n := i * 3
		fmt.Fprintf(&b, "($%d,$%d,$%d,'isc')", n+1, n+2, n+3)
		status := g.Status
		if status == "" {
			status = "y"
		}
		args = append(args, g.Name, g.Description, status)
	}
	b.WriteString(` ON CONFLICT (name) DO UPDATE SET
		description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE newsgroups.description END,
		status = EXCLUDED.status
		WHERE newsgroups.origin = 'isc'`)
	_, err := p.pool.Exec(ctx, b.String(), args...)
	return err
}

func (p *Postgres) ApplyControlGroup(ctx context.Context, name, desc, status string) error {
	if status == "" {
		status = "y"
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO newsgroups (name, description, status, origin)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (name) DO UPDATE SET
			description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE newsgroups.description END,
			status = EXCLUDED.status,
			origin = 'control'`, name, desc, status, OriginControl)
	return err
}

func (p *Postgres) DisableControlGroup(ctx context.Context, name string) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE newsgroups SET status = 'n', origin = 'control' WHERE name = $1`, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// rmgroup for unknown group: record as disabled so ISC won't revive it as wanted.
		_, err = p.pool.Exec(ctx, `
			INSERT INTO newsgroups (name, description, status, origin)
			VALUES ($1, '', 'n', $2)
			ON CONFLICT (name) DO UPDATE SET status = 'n', origin = 'control'`, name, OriginControl)
		return err
	}
	return nil
}

func scanGroup(sc interface{ Scan(dest ...any) error }, g *Group) error {
	return sc.Scan(&g.Name, &g.Description, &g.Status, &g.Low, &g.High, &g.Count, &g.CreatedAt, &g.RetentionDays, &g.RetentionMode, &g.Origin)
}

func (p *Postgres) CountGroups(ctx context.Context) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM newsgroups`).Scan(&n)
	return n, err
}

func (p *Postgres) CountArticles(ctx context.Context) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM articles`).Scan(&n)
	return n, err
}

func (p *Postgres) RecentArticles(ctx context.Context, limit int) ([]StoredArticle, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := p.pool.Query(ctx, `
		SELECT message_id, subject, from_hdr, date_hdr, references_hdr, bytes, lines, stored_at, xref
		FROM articles ORDER BY stored_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredArticle
	for rows.Next() {
		var a StoredArticle
		if err := rows.Scan(&a.MessageID, &a.Subject, &a.From, &a.Date, &a.Refs, &a.Bytes, &a.Lines, &a.StoredAt, &a.Xref); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (p *Postgres) SearchGroups(ctx context.Context, query string, busyOnly bool, limit int) ([]Group, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	q := `SELECT ` + groupSelectCols + ` FROM newsgroups WHERE 1=1`
	args := []any{}
	if busyOnly {
		q += ` AND count > 0`
	}
	query = strings.TrimSpace(query)
	if query != "" {
		args = append(args, "%"+query+"%")
		q += fmt.Sprintf(` AND name ILIKE $%d`, len(args))
	}
	q += ` ORDER BY count DESC, name LIMIT ` + fmt.Sprintf("%d", limit)
	rows, err := p.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := scanGroup(rows, &g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (p *Postgres) ListGroups(ctx context.Context, wildmat string) ([]Group, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+groupSelectCols+` FROM newsgroups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := scanGroup(rows, &g); err != nil {
			return nil, err
		}
		if wildmat != "" && !wmat.Match(wildmat, g.Name) {
			continue
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (p *Postgres) GetGroup(ctx context.Context, name string) (*Group, error) {
	var g Group
	err := scanGroup(p.pool.QueryRow(ctx, `SELECT `+groupSelectCols+` FROM newsgroups WHERE name=$1`, name), &g)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

func (p *Postgres) ArticleNumbers(ctx context.Context, group string, lo, hi int64) ([]int64, error) {
	q := `SELECT o.article_num FROM overview o JOIN newsgroups g ON g.id=o.group_id WHERE g.name=$1`
	args := []any{group}
	if lo > 0 {
		q += fmt.Sprintf(" AND o.article_num >= $%d", len(args)+1)
		args = append(args, lo)
	}
	if hi > 0 {
		q += fmt.Sprintf(" AND o.article_num <= $%d", len(args)+1)
		args = append(args, hi)
	}
	q += " ORDER BY o.article_num"
	rows, err := p.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (p *Postgres) migrateArticleBytea(ctx context.Context) error {
	if _, err := p.pool.Exec(ctx, `ALTER TABLE articles ADD COLUMN IF NOT EXISTS body_text TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("body_text column: %w", err)
	}
	var dataType string
	err := p.pool.QueryRow(ctx, `
		SELECT data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'articles' AND column_name = 'body'`).Scan(&dataType)
	if err != nil {
		return fmt.Errorf("check articles.body type: %w", err)
	}
	if dataType == "bytea" {
		return nil
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE articles SET body_text = body WHERE body_text = '' AND body <> ''`); err != nil {
		return fmt.Errorf("backfill body_text: %w", err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE articles DROP COLUMN IF EXISTS search_tsv`); err != nil {
		return fmt.Errorf("drop old search_tsv: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		ALTER TABLE articles
		ALTER COLUMN headers TYPE BYTEA USING convert_to(headers, 'UTF8'),
		ALTER COLUMN body TYPE BYTEA USING convert_to(body, 'UTF8')`); err != nil {
		return fmt.Errorf("alter articles to bytea: %w", err)
	}
	return tx.Commit(ctx)
}

// pgText sanitizes a string for PostgreSQL TEXT columns (valid UTF-8, no NUL bytes).
func pgText(s string) string {
	s = article.SanitizeUTF8(s)
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	return s
}

func (p *Postgres) GetByNumber(ctx context.Context, group string, num int64) (*StoredArticle, error) {
	a := &StoredArticle{}
	var hdr, body []byte
	var objKey string
	err := p.pool.QueryRow(ctx, `
		SELECT o.article_num, a.message_id, a.headers, a.body, a.object_key, a.bytes, a.lines, a.stored_at, a.xref,
		       a.subject, a.from_hdr, a.date_hdr, a.references_hdr
		FROM overview o
		JOIN newsgroups g ON g.id=o.group_id
		JOIN articles a ON a.id=o.article_id
		WHERE g.name=$1 AND o.article_num=$2`, group, num).
		Scan(&a.Num, &a.MessageID, &hdr, &body, &objKey, &a.Bytes, &a.Lines, &a.StoredAt, &a.Xref,
			&a.Subject, &a.From, &a.Date, &a.Refs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := p.hydrateArticle(ctx, a, hdr, body, objKey); err != nil {
		return nil, err
	}
	return a, nil
}

func (p *Postgres) GetByMsgID(ctx context.Context, msgid string) (*StoredArticle, error) {
	a := &StoredArticle{Num: 0}
	var hdr, body []byte
	var objKey string
	err := p.pool.QueryRow(ctx, `
		SELECT 0, a.message_id, a.headers, a.body, a.object_key, a.bytes, a.lines, a.stored_at, a.xref,
		       a.subject, a.from_hdr, a.date_hdr, a.references_hdr
		FROM articles a WHERE a.message_id=$1`, msgid).
		Scan(&a.Num, &a.MessageID, &hdr, &body, &objKey, &a.Bytes, &a.Lines, &a.StoredAt, &a.Xref,
			&a.Subject, &a.From, &a.Date, &a.Refs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := p.hydrateArticle(ctx, a, hdr, body, objKey); err != nil {
		return nil, err
	}
	return a, nil
}

func (p *Postgres) Overview(ctx context.Context, group string, lo, hi int64) ([]OverviewRow, error) {
	q := `
		SELECT o.article_num, a.subject, a.from_hdr, a.date_hdr, a.message_id, a.references_hdr, a.bytes, a.lines, a.xref
		FROM overview o
		JOIN newsgroups g ON g.id=o.group_id
		JOIN articles a ON a.id=o.article_id
		WHERE g.name=$1`
	args := []any{group}
	if lo > 0 {
		q += fmt.Sprintf(" AND o.article_num >= $%d", len(args)+1)
		args = append(args, lo)
	}
	if hi > 0 {
		q += fmt.Sprintf(" AND o.article_num <= $%d", len(args)+1)
		args = append(args, hi)
	}
	q += " ORDER BY o.article_num"
	rows, err := p.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OverviewRow
	for rows.Next() {
		var r OverviewRow
		if err := rows.Scan(&r.Num, &r.Subject, &r.From, &r.Date, &r.MsgID, &r.Refs, &r.Bytes, &r.Lines, &r.Xref); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *Postgres) Header(ctx context.Context, group string, lo, hi int64, header string) ([]OverviewRow, error) {
	rows, err := p.Overview(ctx, group, lo, hi)
	if err != nil {
		return nil, err
	}
	// Fetch headers for non-overview fields.
	for i := range rows {
		a, err := p.GetByNumber(ctx, group, rows[i].Num)
		if err != nil || a == nil {
			continue
		}
		rows[i].Header = pickHeader(header, a)
	}
	return rows, nil
}

func pickHeader(header string, a *StoredArticle) string {
	switch strings.ToLower(header) {
	case "subject":
		return a.Subject
	case "from":
		return a.From
	case "date":
		return a.Date
	case "message-id":
		return a.MessageID
	case "references":
		return a.Refs
	case ":bytes":
		return fmt.Sprintf("%d", a.Bytes)
	case ":lines":
		return fmt.Sprintf("%d", a.Lines)
	case "xref":
		return a.Xref
	default:
		for _, line := range strings.Split(a.Headers, "\r\n") {
			k, v, ok := strings.Cut(line, ":")
			if ok && strings.EqualFold(k, header) {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
}

func (p *Postgres) NewNews(ctx context.Context, wildmat string, since time.Time) ([]string, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT DISTINCT a.message_id
		FROM articles a
		JOIN overview o ON o.article_id=a.id
		JOIN newsgroups g ON g.id=o.group_id
		WHERE a.stored_at >= $1
		ORDER BY a.message_id`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	if wildmat == "" || wildmat == "*" {
		return out, rows.Err()
	}
	// Filter by group membership.
	var filtered []string
	for _, id := range out {
		var names []string
		r2, err := p.pool.Query(ctx, `
			SELECT g.name FROM overview o JOIN newsgroups g ON g.id=o.group_id
			JOIN articles a ON a.id=o.article_id WHERE a.message_id=$1`, id)
		if err != nil {
			return nil, err
		}
		for r2.Next() {
			var n string
			_ = r2.Scan(&n)
			names = append(names, n)
		}
		r2.Close()
		for _, n := range names {
			if wmat.Match(wildmat, n) {
				filtered = append(filtered, id)
				break
			}
		}
	}
	return filtered, nil
}

func (p *Postgres) NewGroups(ctx context.Context, since time.Time) ([]Group, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+groupSelectCols+` FROM newsgroups WHERE created_at >= $1 ORDER BY name`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := scanGroup(rows, &g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (p *Postgres) HasMessageID(ctx context.Context, msgid string) (bool, error) {
	var n int
	err := p.pool.QueryRow(ctx, `SELECT 1 FROM history WHERE message_id=$1`, msgid).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (p *Postgres) Post(ctx context.Context, headers, body, msgid, subject, from, date, refs, xrefHost string, bytes, lines int, groups []string, isBinary bool) (*PostResult, error) {
	blobs, blobPrefix, _ := p.getObjectStore()
	var objKey string
	hdrBytes := []byte(headers)
	bodyBytes := []byte(body)
	bodyText := p.indexedBodyText(body, isBinary)
	pathHdr := pgText(pathFromHeaders(headers))

	// Upload payload to object storage before opening the Postgres transaction
	// so destination-group FOR UPDATE row locks and DB pool connections are
	// never held across a network S3 PUT.
	if blobs != nil {
		if has, err := p.HasMessageID(ctx, msgid); err != nil {
			return nil, err
		} else if has {
			return nil, ErrDuplicate
		}
		var hasGroup int
		err := p.pool.QueryRow(ctx, `SELECT 1 FROM newsgroups WHERE name = ANY($1) AND status <> 'n' LIMIT 1`, groups).Scan(&hasGroup)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoGroup
		}
		if err != nil {
			return nil, err
		}
		objKey = objstore.KeyForMessageID(blobPrefix, msgid, time.Now().UTC())
		if err := blobs.Put(ctx, objKey, objstore.EncodeArticle(headers, body), "message/news"); err != nil {
			return nil, fmt.Errorf("store article object: %w", err)
		}
		hdrBytes = []byte{}
		bodyBytes = []byte{}
	}

	cleanupObj := func() {
		if blobs == nil || objKey == "" {
			return
		}
		if derr := blobs.Delete(ctx, objKey); derr != nil && !errors.Is(derr, objstore.ErrNotFound) {
			p.blobMu.RLock()
			lg := p.blobLog
			p.blobMu.RUnlock()
			if lg != nil {
				lg.Printf("object cleanup %s: %v", objKey, derr)
			}
		}
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		cleanupObj()
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Claim Message-ID first so concurrent IHAVE from two peers maps to ErrDuplicate
	// instead of a unique-violation 403 on the articles insert.
	tag, err := tx.Exec(ctx, `INSERT INTO history (message_id) VALUES ($1) ON CONFLICT DO NOTHING`, msgid)
	if err != nil {
		cleanupObj()
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		// Another writer won the race for this Message-ID (and the same
		// deterministic object key). Do not delete the winner's object.
		return nil, ErrDuplicate
	}

	type ginfo struct {
		id   int64
		num  int64
		name string
	}
	var used []ginfo
	for _, name := range groups {
		var id, high int64
		var status string
		err := tx.QueryRow(ctx, `SELECT id, high, status FROM newsgroups WHERE name=$1 FOR UPDATE`, name).Scan(&id, &high, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			cleanupObj()
			return nil, err
		}
		if status == "n" {
			continue // blocked / no-posting
		}
		high++
		if _, err := tx.Exec(ctx, `UPDATE newsgroups SET high=$1, low=CASE WHEN low=0 THEN $1 ELSE low END, count=count+1 WHERE id=$2`, high, id); err != nil {
			cleanupObj()
			return nil, err
		}
		used = append(used, ginfo{id: id, num: high, name: name})
	}
	if len(used) == 0 {
		cleanupObj()
		return nil, ErrNoGroup
	}

	var xrefParts []string
	nums := map[string]int64{}
	for _, u := range used {
		xrefParts = append(xrefParts, fmt.Sprintf("%s:%d", u.name, u.num))
		nums[u.name] = u.num
	}
	xref := xrefHost + " " + strings.Join(xrefParts, " ")
	if servedHdr := article.WithXref(headers, xref); len(servedHdr) != len(headers) {
		bytes += len(servedHdr) - len(headers)
	}

	var artID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO articles (message_id, subject, from_hdr, date_hdr, references_hdr, bytes, lines, headers, body, body_text, xref, is_binary, object_key, path_hdr)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id`,
		msgid, pgText(subject), pgText(from), pgText(date), pgText(refs), bytes, lines, hdrBytes, bodyBytes, bodyText, xref, isBinary, objKey, pathHdr).Scan(&artID)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrDuplicate
		}
		cleanupObj()
		return nil, err
	}
	for _, u := range used {
		if _, err := tx.Exec(ctx, `INSERT INTO overview (group_id, article_num, article_id) VALUES ($1,$2,$3)`, u.id, u.num, artID); err != nil {
			cleanupObj()
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		cleanupObj()
		return nil, err
	}
	return &PostResult{MessageID: msgid, Xref: xref, Numbers: nums}, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "23505"
	}
	msg := err.Error()
	return strings.Contains(msg, "23505") || strings.Contains(msg, "duplicate key")
}

func (p *Postgres) Next(ctx context.Context, group string, cur int64) (*StoredArticle, error) {
	a := &StoredArticle{}
	var hdr, body []byte
	var objKey string
	err := p.pool.QueryRow(ctx, `
		SELECT o.article_num, a.message_id, a.headers, a.body, a.object_key, a.bytes, a.lines, a.stored_at, a.xref,
		       a.subject, a.from_hdr, a.date_hdr, a.references_hdr
		FROM overview o JOIN newsgroups g ON g.id=o.group_id JOIN articles a ON a.id=o.article_id
		WHERE g.name=$1 AND o.article_num > $2
		ORDER BY o.article_num LIMIT 1`, group, cur).
		Scan(&a.Num, &a.MessageID, &hdr, &body, &objKey, &a.Bytes, &a.Lines, &a.StoredAt, &a.Xref,
			&a.Subject, &a.From, &a.Date, &a.Refs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := p.hydrateArticle(ctx, a, hdr, body, objKey); err != nil {
		return nil, err
	}
	return a, nil
}

func (p *Postgres) Prev(ctx context.Context, group string, cur int64) (*StoredArticle, error) {
	a := &StoredArticle{}
	var hdr, body []byte
	var objKey string
	err := p.pool.QueryRow(ctx, `
		SELECT o.article_num, a.message_id, a.headers, a.body, a.object_key, a.bytes, a.lines, a.stored_at, a.xref,
		       a.subject, a.from_hdr, a.date_hdr, a.references_hdr
		FROM overview o JOIN newsgroups g ON g.id=o.group_id JOIN articles a ON a.id=o.article_id
		WHERE g.name=$1 AND o.article_num < $2
		ORDER BY o.article_num DESC LIMIT 1`, group, cur).
		Scan(&a.Num, &a.MessageID, &hdr, &body, &objKey, &a.Bytes, &a.Lines, &a.StoredAt, &a.Xref,
			&a.Subject, &a.From, &a.Date, &a.Refs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := p.hydrateArticle(ctx, a, hdr, body, objKey); err != nil {
		return nil, err
	}
	return a, nil
}
