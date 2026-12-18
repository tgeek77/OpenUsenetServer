package objstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ErrNotFound is returned when an object or bucket does not exist (HTTP 404).
var ErrNotFound = errors.New("object not found")

// BlobStore is the minimal object storage contract used by OpenUsenetServer to
// offload article headers and bodies out of PostgreSQL.
type BlobStore interface {
	EnsureBucket(ctx context.Context) error
	Put(ctx context.Context, key string, data []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// Config describes an S3-compatible bucket (MinIO, AWS S3, Cloudflare R2,
// Backblaze B2, Garage, Ceph RGW, Wasabi, etc.).
type Config struct {
	Endpoint     string
	Region       string
	Bucket       string
	Prefix       string
	AccessKey    string
	SecretKey    string
	PathStyle    bool
	CreateBucket bool
	HTTPClient   *http.Client
}

// S3Client is a lightweight, zero-dependency AWS Signature Version 4 S3 client.
type S3Client struct {
	endpoint     *url.URL
	region       string
	bucket       string
	prefix       string
	accessKey    string
	secretKey    string
	pathStyle    bool
	createBucket bool
	http         *http.Client
	now          func() time.Time
}

// NewS3 validates cfg and returns an S3Client ready for Put/Get/Delete.
func NewS3(cfg Config) (*S3Client, error) {
	ep := strings.TrimSpace(cfg.Endpoint)
	if ep == "" {
		return nil, errors.New("object storage: endpoint is required")
	}
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("object storage: invalid endpoint %q", cfg.Endpoint)
	}
	bucket := strings.Trim(strings.TrimSpace(cfg.Bucket), "/")
	if bucket == "" {
		return nil, errors.New("object storage: bucket is required")
	}
	ak := strings.TrimSpace(cfg.AccessKey)
	sk := strings.TrimSpace(cfg.SecretKey)
	if ak == "" || sk == "" {
		return nil, errors.New("object storage: access_key and secret_key are required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix != "" {
		prefix += "/"
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	}
	return &S3Client{
		endpoint:     u,
		region:       region,
		bucket:       bucket,
		prefix:       prefix,
		accessKey:    ak,
		secretKey:    sk,
		pathStyle:    cfg.PathStyle,
		createBucket: cfg.CreateBucket,
		http:         cli,
		now:          func() time.Time { return time.Now().UTC() },
	}, nil
}

// Bucket returns the configured bucket name.
func (c *S3Client) Bucket() string { return c.bucket }

// Prefix returns the normalized key prefix (empty or ending with "/").
func (c *S3Client) Prefix() string { return c.prefix }

// Endpoint returns the base endpoint URL string.
func (c *S3Client) Endpoint() string { return c.endpoint.String() }

// KeyForMessageID returns a deterministic, evenly distributed object key for a
// Usenet Message-ID, partitioned by year/month.
func KeyForMessageID(prefix, msgid string, t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	t = t.UTC()
	sum := sha256.Sum256([]byte(msgid))
	h := hex.EncodeToString(sum[:])
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p != "" {
		p += "/"
	}
	return fmt.Sprintf("%sarticles/%04d/%02d/%s/%s.eml", p, t.Year(), t.Month(), h[:2], h)
}

// EncodeArticle encodes Usenet headers and body into a standard RFC 5536
// message/news blob suitable for storing as an .eml object.
func EncodeArticle(headers, body string) []byte {
	var b bytes.Buffer
	b.Grow(len(headers) + 4 + len(body))
	b.WriteString(headers)
	b.WriteString("\r\n\r\n")
	b.WriteString(body)
	return b.Bytes()
}

// DecodeArticle splits an RFC 5536 message blob back into headers and body.
func DecodeArticle(raw []byte) (headers, body string) {
	if h, b, ok := bytes.Cut(raw, []byte("\r\n\r\n")); ok {
		return string(h), string(b)
	}
	if h, b, ok := bytes.Cut(raw, []byte("\n\n")); ok {
		return string(h), string(b)
	}
	return string(raw), ""
}

// EnsureBucket verifies the bucket exists and, when CreateBucket is enabled,
// creates it if missing (404).
func (c *S3Client) EnsureBucket(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodHead, "", nil, "")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("object storage: head bucket %q: status %d", c.bucket, resp.StatusCode)
	}
	if !c.createBucket {
		return fmt.Errorf("object storage: bucket %q does not exist (and create_bucket is disabled)", c.bucket)
	}
	var body []byte
	if c.region != "" && c.region != "us-east-1" {
		body = []byte(fmt.Sprintf(
			`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>%s</LocationConstraint></CreateBucketConfiguration>`,
			c.region))
	}
	resp, err = c.do(ctx, http.MethodPut, "", body, "application/xml")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusConflict {
		if bytes.Contains(raw, []byte("BucketAlreadyOwnedByYou")) {
			return nil
		}
		if bytes.Contains(raw, []byte("BucketAlreadyExists")) {
			// Some S3-compatible servers return BucketAlreadyExists even for a
			// bucket you already own, while AWS S3 uses it when another account
			// owns the bucket name. Confirm access with HEAD before succeeding.
			hresp, herr := c.do(ctx, http.MethodHead, "", nil, "")
			if herr == nil {
				_, _ = io.Copy(io.Discard, hresp.Body)
				_ = hresp.Body.Close()
				if hresp.StatusCode >= 200 && hresp.StatusCode < 300 {
					return nil
				}
			}
		}
	}
	return formatS3Error("create bucket", c.bucket, resp.StatusCode, raw)
}

// Put uploads data under key.
func (c *S3Client) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if contentType == "" {
		contentType = "message/news"
	}
	resp, err := c.do(ctx, http.MethodPut, key, data, contentType)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return formatS3Error("put object", key, resp.StatusCode, raw)
}

// Get downloads the object stored under key.
func (c *S3Client) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, key, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, formatS3Error("get object", key, resp.StatusCode, raw)
	}
	return io.ReadAll(resp.Body)
}

// Delete removes key from the bucket. Missing keys (404) are treated as success.
func (c *S3Client) Delete(ctx context.Context, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, key, nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return formatS3Error("delete object", key, resp.StatusCode, raw)
}

func (c *S3Client) objectURL(key string) (reqURL, host, canonicalURI string) {
	key = strings.TrimLeft(key, "/")
	basePath := strings.TrimRight(c.endpoint.Path, "/")
	if c.pathStyle {
		host = c.endpoint.Host
		if key == "" {
			canonicalURI = escapeS3Path(basePath + "/" + c.bucket)
		} else {
			canonicalURI = escapeS3Path(basePath + "/" + c.bucket + "/" + key)
		}
	} else {
		host = c.bucket + "." + c.endpoint.Host
		if key == "" {
			canonicalURI = escapeS3Path(basePath + "/")
		} else {
			canonicalURI = escapeS3Path(basePath + "/" + key)
		}
	}
	reqURL = fmt.Sprintf("%s://%s%s", c.endpoint.Scheme, host, canonicalURI)
	return reqURL, host, canonicalURI
}

func (c *S3Client) do(ctx context.Context, method, key string, payload []byte, contentType string) (*http.Response, error) {
	reqURL, host, canonicalURI := c.objectURL(key)
	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, body)
	if err != nil {
		return nil, err
	}
	req.Host = host
	if len(payload) > 0 {
		req.ContentLength = int64(len(payload))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	c.signV4(req, host, canonicalURI, payload)
	return c.http.Do(req)
}

func (c *S3Client) signV4(req *http.Request, host, canonicalURI string, payload []byte) {
	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	sum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(sum[:])

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	headers := map[string]string{
		"host":                 strings.ToLower(host),
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		headers["content-type"] = strings.TrimSpace(ct)
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHdrs strings.Builder
	for _, k := range keys {
		canonHdrs.WriteString(k)
		canonHdrs.WriteByte(':')
		canonHdrs.WriteString(headers[k])
		canonHdrs.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery(req.URL.Query()),
		canonHdrs.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalReq))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authz := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, scope, signedHeaders, sig)
	req.Header.Set("Authorization", authz)
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(data))
	return m.Sum(nil)
}

func escapeS3Path(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = awsURIEncode(seg)
	}
	return strings.Join(parts, "/")
}

func canonicalQuery(vals url.Values) string {
	if len(vals) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vs := range vals {
		ek := awsURIEncode(k)
		if len(vs) == 0 {
			pairs = append(pairs, kv{ek, ""})
			continue
		}
		for _, v := range vs {
			pairs = append(pairs, kv{ek, awsURIEncode(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func awsURIEncode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

type s3ErrorXML struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func formatS3Error(op, target string, status int, raw []byte) error {
	var se s3ErrorXML
	if len(raw) > 0 && xml.Unmarshal(raw, &se) == nil && (se.Code != "" || se.Message != "") {
		return fmt.Errorf("object storage: %s %q: HTTP %d (%s: %s)", op, target, status, se.Code, se.Message)
	}
	return fmt.Errorf("object storage: %s %q: HTTP %d", op, target, status)
}
