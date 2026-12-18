package reader

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"openusenet/internal/article"
	"openusenet/internal/nntp"
	"openusenet/internal/store"
)

const (
	TLSAuto     = "auto"
	TLSPlain    = "plain"
	TLSStartTLS = "starttls"
	TLSImplicit = "tls"
)

// ServerConfig holds the remote NNTP server connection settings for standalone mode.
type ServerConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	TLS      string `json:"tls"` // auto, plain, starttls, tls
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
}

func (c ServerConfig) Normalize() ServerConfig {
	c.Host = strings.TrimSpace(c.Host)
	c.Username = strings.TrimSpace(c.Username)
	switch strings.ToLower(strings.TrimSpace(c.TLS)) {
	case "", TLSAuto:
		c.TLS = TLSAuto
	case TLSPlain, "none", "off":
		c.TLS = TLSPlain
	case TLSStartTLS, "start-tls":
		c.TLS = TLSStartTLS
	case TLSImplicit, "ssl", "nntps", "implicit":
		c.TLS = TLSImplicit
	default:
		c.TLS = strings.ToLower(strings.TrimSpace(c.TLS))
	}
	if c.Port <= 0 {
		if c.TLS == TLSImplicit {
			c.Port = 563
		} else {
			c.Port = 119
		}
	}
	return c
}

func (c ServerConfig) Validate() error {
	c = c.Normalize()
	if c.Host == "" {
		return errors.New("NNTP host is required")
	}
	if strings.ContainsAny(c.Host, " \t\r\n/") || strings.Contains(c.Host, "://") {
		return errors.New("NNTP host must be a hostname or IP without a scheme")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port must be 1-65535")
	}
	switch c.TLS {
	case TLSAuto, TLSPlain, TLSStartTLS, TLSImplicit:
	default:
		return errors.New("tls must be auto, plain, starttls, or tls")
	}
	if strings.ContainsAny(c.Username, "\r\n") || strings.ContainsAny(c.Password, "\r\n") {
		return errors.New("credentials must not contain newlines")
	}
	return nil
}

func (c ServerConfig) Addr() string {
	c = c.Normalize()
	return net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
}

// NNTPClient talks to any RFC 3977 / 4642 NNTP server on behalf of the standalone reader.
type NNTPClient struct {
	timeout time.Duration

	mu          sync.Mutex
	cacheHost   string
	cacheAt     time.Time
	cachedList  []store.Group
	ovCache     map[string][]store.OverviewRow
}

func NewNNTPClient() *NNTPClient {
	return &NNTPClient{
		timeout: 20 * time.Second,
		ovCache: map[string][]store.OverviewRow{},
	}
}

func (c *NNTPClient) InvalidateCache() {
	c.mu.Lock()
	c.cacheHost = ""
	c.cacheAt = time.Time{}
	c.cachedList = nil
	c.ovCache = map[string][]store.OverviewRow{}
	c.mu.Unlock()
}

type nntpSession struct {
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
}

func (s *nntpSession) close() {
	if s.conn != nil {
		_, _ = s.w.WriteString("QUIT\r\n")
		_ = s.w.Flush()
		_ = s.conn.Close()
	}
}

func (s *nntpSession) cmd(format string, args ...any) (int, string, error) {
	line := fmt.Sprintf(format, args...)
	if _, err := s.w.WriteString(line + "\r\n"); err != nil {
		return 0, "", err
	}
	if err := s.w.Flush(); err != nil {
		return 0, "", err
	}
	return s.readReply()
}

func (s *nntpSession) readReply() (int, string, error) {
	line, err := s.r.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) < 3 {
		return 0, line, fmt.Errorf("short NNTP reply %q", line)
	}
	code, err := strconv.Atoi(line[:3])
	if err != nil {
		return 0, line, fmt.Errorf("bad NNTP reply %q", line)
	}
	return code, strings.TrimSpace(line[3:]), nil
}

func (s *nntpSession) readBlock() ([]string, error) {
	var lines []string
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "." {
			return lines, nil
		}
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		lines = append(lines, line)
	}
}

func (c *NNTPClient) dial(ctx context.Context, cfg ServerConfig) (*nntpSession, int, error) {
	cfg = cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, 0, err
	}
	d := &net.Dialer{Timeout: c.timeout}
	addr := cfg.Addr()
	useImplicitTLS := cfg.TLS == TLSImplicit || (cfg.TLS == TLSAuto && cfg.Port == 563)

	var conn net.Conn
	var err error
	if useImplicitTLS {
		td := &tls.Dialer{
			NetDialer: d,
			Config:    &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12},
		}
		conn, err = td.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("connect %s: %w", addr, err)
	}
	deadline := time.Now().Add(c.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	sess := &nntpSession{
		conn: conn,
		r:    bufio.NewReaderSize(conn, 64*1024),
		w:    bufio.NewWriterSize(conn, 16*1024),
	}
	greetCode, greetMsg, err := sess.readReply()
	if err != nil {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("greeting: %w", err)
	}
	if greetCode != 200 && greetCode != 201 {
		_ = conn.Close()
		return nil, greetCode, fmt.Errorf("server rejected connection: %d %s", greetCode, greetMsg)
	}

	if cfg.TLS == TLSStartTLS {
		code, msg, err := sess.cmd("STARTTLS")
		if err != nil {
			_ = conn.Close()
			return nil, 0, fmt.Errorf("STARTTLS: %w", err)
		}
		if code != 382 {
			_ = conn.Close()
			return nil, code, fmt.Errorf("STARTTLS failed: %d %s", code, msg)
		}
		tc := tls.Client(conn, &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, 0, fmt.Errorf("TLS handshake: %w", err)
		}
		sess.conn = tc
		sess.r = bufio.NewReaderSize(tc, 64*1024)
		sess.w = bufio.NewWriterSize(tc, 16*1024)
	}

	// Switch to reader mode when talking to INN/Diablo hybrid servers (ignore 500/502).
	if code, _, err := sess.cmd("MODE READER"); err == nil && (code == 200 || code == 201) {
		greetCode = code
	}

	if cfg.Username != "" {
		if err := authenticate(sess, cfg.Username, cfg.Password); err != nil {
			sess.close()
			return nil, 0, err
		}
	}
	return sess, greetCode, nil
}

func authenticate(sess *nntpSession, user, pass string) error {
	code, msg, err := sess.cmd("AUTHINFO USER %s", user)
	if err != nil {
		return fmt.Errorf("AUTHINFO USER: %w", err)
	}
	if code == 281 {
		return nil
	}
	if code != 381 {
		return fmt.Errorf("AUTHINFO USER failed: %d %s", code, msg)
	}
	code, msg, err = sess.cmd("AUTHINFO PASS %s", pass)
	if err != nil {
		return fmt.Errorf("AUTHINFO PASS: %w", err)
	}
	if code != 281 {
		return fmt.Errorf("AUTHINFO PASS failed: %d %s", code, msg)
	}
	return nil
}

// Test verifies connectivity (and credentials if provided) against cfg.
func (c *NNTPClient) Test(ctx context.Context, cfg ServerConfig) (canPost bool, err error) {
	sess, code, err := c.dial(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer sess.close()
	return code == 200, nil
}

// SearchGroups returns groups matching query (substring match, cached for 10m).
func (c *NNTPClient) SearchGroups(ctx context.Context, cfg ServerConfig, query string, busyOnly bool, limit int) ([]store.Group, error) {
	if limit <= 0 {
		limit = 30
	}
	if limit > 500 {
		limit = 500
	}
	all, err := c.listGroups(ctx, cfg)
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]store.Group, 0, limit)
	for _, g := range all {
		if busyOnly && g.Count <= 0 {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(g.Name), q) && !strings.Contains(strings.ToLower(g.Description), q) {
			continue
		}
		out = append(out, g)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (c *NNTPClient) listGroups(ctx context.Context, cfg ServerConfig) ([]store.Group, error) {
	key := cfg.Addr() + "|" + cfg.Username
	c.mu.Lock()
	if c.cacheHost == key && time.Since(c.cacheAt) < 10*time.Minute && len(c.cachedList) > 0 {
		out := c.cachedList
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	sess, _, err := c.dial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer sess.close()

	code, msg, err := sess.cmd("LIST ACTIVE")
	if err != nil {
		return nil, err
	}
	if code != 215 {
		return nil, fmt.Errorf("LIST ACTIVE: %d %s", code, msg)
	}
	lines, err := sess.readBlock()
	if err != nil {
		return nil, err
	}
	groups := make([]store.Group, 0, len(lines))
	idx := make(map[string]int, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		hi, _ := strconv.ParseInt(fields[1], 10, 64)
		lo, _ := strconv.ParseInt(fields[2], 10, 64)
		cnt := int64(0)
		if hi >= lo && hi > 0 {
			cnt = hi - lo + 1
		}
		idx[fields[0]] = len(groups)
		groups = append(groups, store.Group{
			Name:   fields[0],
			Low:    lo,
			High:   hi,
			Count:  cnt,
			Status: fields[3],
		})
	}
	// Best-effort descriptions.
	if code, _, err := sess.cmd("LIST NEWSGROUPS"); err == nil && code == 215 {
		if dlines, err := sess.readBlock(); err == nil {
			for _, dl := range dlines {
				name, desc, ok := splitGroupDesc(dl)
				if !ok {
					continue
				}
				if i, exists := idx[name]; exists {
					groups[i].Description = desc
				}
			}
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })

	c.mu.Lock()
	c.cacheHost = key
	c.cacheAt = time.Now()
	c.cachedList = groups
	c.mu.Unlock()
	return groups, nil
}

func splitGroupDesc(line string) (string, string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", "", false
	}
	i := strings.IndexAny(line, " \t")
	if i <= 0 {
		return line, "", true
	}
	return line[:i], strings.TrimSpace(line[i+1:]), true
}

// Group selects a group and returns its low, high, and estimated article count.
func (c *NNTPClient) Group(ctx context.Context, cfg ServerConfig, name string) (*store.Group, error) {
	if err := validGroupName(name); err != nil {
		return nil, err
	}
	sess, _, err := c.dial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer sess.close()
	return selectGroup(sess, name)
}

func selectGroup(sess *nntpSession, name string) (*store.Group, error) {
	code, msg, err := sess.cmd("GROUP %s", name)
	if err != nil {
		return nil, err
	}
	if code == 411 {
		return nil, store.ErrNoGroup
	}
	if code != 211 {
		return nil, fmt.Errorf("GROUP %s: %d %s", name, code, msg)
	}
	fields := strings.Fields(msg)
	if len(fields) < 3 {
		return nil, fmt.Errorf("GROUP %s: unexpected reply %q", name, msg)
	}
	cnt, _ := strconv.ParseInt(fields[0], 10, 64)
	lo, _ := strconv.ParseInt(fields[1], 10, 64)
	hi, _ := strconv.ParseInt(fields[2], 10, 64)
	return &store.Group{Name: name, Low: lo, High: hi, Count: cnt, Status: "y"}, nil
}

// Overview fetches XOVER/OVER rows for group in [lo, hi] (or the latest limit rows).
func (c *NNTPClient) Overview(ctx context.Context, cfg ServerConfig, name string, lo, hi int64, limit int) (*store.Group, []store.OverviewRow, error) {
	if err := validGroupName(name); err != nil {
		return nil, nil, err
	}
	if limit <= 0 {
		limit = 500
	}
	if limit > 2000 {
		limit = 2000
	}
	sess, _, err := c.dial(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	defer sess.close()

	g, err := selectGroup(sess, name)
	if err != nil {
		return nil, nil, err
	}
	if g.High <= 0 {
		return g, []store.OverviewRow{}, nil
	}
	if lo <= 0 && hi <= 0 {
		hi = g.High
		lo = g.High - int64(limit) + 1
		if lo < g.Low {
			lo = g.Low
		}
		if lo <= 0 {
			lo = 1
		}
	}
	code, msg, err := sess.cmd("XOVER %d-%d", lo, hi)
	if err != nil {
		return nil, nil, err
	}
	if code == 500 || code == 501 {
		code, msg, err = sess.cmd("OVER %d-%d", lo, hi)
		if err != nil {
			return nil, nil, err
		}
	}
	if code == 420 || code == 423 {
		return g, []store.OverviewRow{}, nil
	}
	if code != 224 {
		return nil, nil, fmt.Errorf("XOVER: %d %s", code, msg)
	}
	lines, err := sess.readBlock()
	if err != nil {
		return nil, nil, err
	}
	rows := make([]store.OverviewRow, 0, len(lines))
	for _, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		num, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			continue
		}
		row := store.OverviewRow{
			Num:     num,
			Subject: article.DecodeWords(parts[1]),
			From:    article.DecodeWords(parts[2]),
			Date:    parts[3],
			MsgID:   parts[4],
		}
		if len(parts) > 5 {
			row.Refs = parts[5]
		}
		if len(parts) > 6 {
			row.Bytes, _ = strconv.Atoi(parts[6])
		}
		if len(parts) > 7 {
			row.Lines, _ = strconv.Atoi(parts[7])
		}
		if len(parts) > 8 {
			row.Xref = strings.TrimPrefix(parts[8], "Xref: ")
		}
		rows = append(rows, row)
	}
	if len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	c.mu.Lock()
	c.ovCache[name] = rows
	c.mu.Unlock()
	return g, rows, nil
}

// SearchCached searches cached overview rows across subscribed/opened groups (standard NNTP has no full-text body index).
func (c *NNTPClient) SearchCached(query, group string, limit int) []store.ArticleSearchHit {
	if limit <= 0 {
		limit = 40
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return []store.ArticleSearchHit{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var hits []store.ArticleSearchHit
	for gname, rows := range c.ovCache {
		if group != "" && gname != group {
			continue
		}
		for i := len(rows) - 1; i >= 0; i-- {
			r := rows[i]
			if strings.Contains(strings.ToLower(r.Subject), q) || strings.Contains(strings.ToLower(r.From), q) {
				hits = append(hits, store.ArticleSearchHit{
					MessageID: r.MsgID,
					Group:     gname,
					Num:       r.Num,
					Subject:   r.Subject,
					From:      r.From,
					Date:      r.Date,
				})
				if len(hits) >= limit {
					return hits
				}
			}
		}
	}
	return hits
}

// ArticleDetail is a decoded article ready for the reader UI.
type ArticleDetail struct {
	Group      string `json:"group"`
	Num        int64  `json:"num"`
	MessageID  string `json:"message_id"`
	Subject    string `json:"subject"`
	From       string `json:"from"`
	Date       string `json:"date"`
	References string `json:"references"`
	Headers    string `json:"headers"`
	Body       string `json:"body"`
	Next       int64  `json:"next"`
	Prev       int64  `json:"prev"`
}

// Article fetches a single article by group + number along with prev/next pointers.
func (c *NNTPClient) Article(ctx context.Context, cfg ServerConfig, name string, num int64) (*ArticleDetail, error) {
	if err := validGroupName(name); err != nil {
		return nil, err
	}
	sess, _, err := c.dial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer sess.close()

	if _, err := selectGroup(sess, name); err != nil {
		return nil, err
	}
	code, msg, err := sess.cmd("ARTICLE %d", num)
	if err != nil {
		return nil, err
	}
	if code == 423 || code == 430 {
		return nil, nil
	}
	if code != 220 {
		return nil, fmt.Errorf("ARTICLE %d: %d %s", num, code, msg)
	}
	lines, err := sess.readBlock()
	if err != nil {
		return nil, err
	}
	raw := strings.Join(lines, "\r\n") + "\r\n"
	hdrs, body, ok := strings.Cut(raw, "\r\n\r\n")
	if !ok {
		hdrs = strings.TrimRight(raw, "\r\n")
		body = ""
	}
	var subj, from, date, msgid, refs string
	if art, err := article.ParseLenient([]byte(raw)); err == nil {
		subj = art.Get("Subject")
		from = art.Get("From")
		date = art.Get("Date")
		msgid = art.Get("Message-ID")
		refs = art.Get("References")
	}

	var prevNum, nextNum int64
	if pcode, pmsg, err := sess.cmd("LAST"); err == nil && pcode == 223 {
		if f := strings.Fields(pmsg); len(f) > 0 {
			prevNum, _ = strconv.ParseInt(f[0], 10, 64)
		}
		// Return pointer to num before calling NEXT.
		_, _, _ = sess.cmd("STAT %d", num)
	}
	if ncode, nmsg, err := sess.cmd("NEXT"); err == nil && ncode == 223 {
		if f := strings.Fields(nmsg); len(f) > 0 {
			nextNum, _ = strconv.ParseInt(f[0], 10, 64)
		}
	}

	return &ArticleDetail{
		Group:      name,
		Num:        num,
		MessageID:  msgid,
		Subject:    article.DecodeWords(subj),
		From:       article.DecodeWords(from),
		Date:       date,
		References: refs,
		Headers:    article.DecodeHeaderBlock(hdrs),
		Body:       article.DecodeBodyForDisplay(hdrs, body),
		Prev:       prevNum,
		Next:       nextNum,
	}, nil
}

// PostInput is the web compose payload for standalone NNTP POST.
type PostInput struct {
	From         string `json:"from"`
	Newsgroups   string `json:"newsgroups"`
	Subject      string `json:"subject"`
	Body         string `json:"body"`
	References   string `json:"references"`
	ReplyToMsgID string `json:"reply_to_msgid"`
}

// Post submits an article to the remote NNTP server via POST.
func (c *NNTPClient) Post(ctx context.Context, cfg ServerConfig, in PostInput) (string, error) {
	from := strings.TrimSpace(in.From)
	groups := strings.TrimSpace(in.Newsgroups)
	subj := strings.TrimSpace(in.Subject)
	if from == "" || groups == "" || subj == "" {
		return "", errors.New("From, Newsgroups, and Subject are required")
	}
	if strings.ContainsAny(from+groups+subj+in.References, "\r\n") {
		return "", errors.New("headers must not contain newlines")
	}
	sess, greet, err := c.dial(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer sess.close()
	if greet == 201 && cfg.Username == "" {
		return "", errors.New("remote server does not permit posting without authentication")
	}

	code, msg, err := sess.cmd("POST")
	if err != nil {
		return "", err
	}
	if code != 340 {
		return "", fmt.Errorf("POST rejected: %d %s", code, msg)
	}

	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("Newsgroups: " + groups + "\r\n")
	b.WriteString("Subject: " + subj + "\r\n")
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	if refs := strings.TrimSpace(in.References); refs != "" {
		b.WriteString("References: " + refs + "\r\n")
	}
	b.WriteString("User-Agent: OpenUsenetReader/" + nntp.Version + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("\r\n")

	body := strings.ReplaceAll(in.Body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, ".") {
			b.WriteByte('.')
		}
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	b.WriteString(".\r\n")

	if _, err := sess.w.WriteString(b.String()); err != nil {
		return "", err
	}
	if err := sess.w.Flush(); err != nil {
		return "", err
	}
	code, msg, err = sess.readReply()
	if err != nil {
		return "", err
	}
	if code != 240 {
		return "", fmt.Errorf("POST failed: %d %s", code, msg)
	}
	// Some servers echo the assigned Message-ID in the 240 response.
	for _, f := range strings.Fields(msg) {
		if strings.HasPrefix(f, "<") && strings.HasSuffix(f, ">") {
			return f, nil
		}
	}
	return msg, nil
}

func validGroupName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, " \t\r\n/") {
		return errors.New("invalid newsgroup name")
	}
	return nil
}
