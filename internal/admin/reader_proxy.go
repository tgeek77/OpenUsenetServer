package admin

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"openusenet/internal/store"
)

func (p *Portal) initReaderProxy() {
	if p.cfg.Reader.Enabled != nil && !*p.cfg.Reader.Enabled {
		return
	}
	raw := strings.TrimSpace(p.cfg.Reader.URL)
	if raw == "" {
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if p.log != nil {
			p.log.Printf("invalid OPENUSENET_READER_URL %q: %v", raw, err)
		}
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "newsreader container is not running"})
	}
	p.readerURL = strings.TrimRight(raw, "/")
	p.readerProxy = proxy
	p.readerProbeCli = &http.Client{Timeout: 500 * time.Millisecond}
}

func (p *Portal) readerDisabled() bool {
	return p.cfg.Reader.Enabled != nil && !*p.cfg.Reader.Enabled
}

// readerAvailable reports whether the web newsreader should be shown in the portal.
// When an external reader container URL is configured, availability follows its /healthz.
func (p *Portal) readerAvailable(ctx context.Context) bool {
	if p.readerDisabled() {
		return false
	}
	if p.readerProxy == nil {
		return true
	}
	p.readerProbeMu.Lock()
	ttl := 200 * time.Millisecond
	if p.readerProbeOK {
		ttl = 2 * time.Second
	}
	if time.Since(p.readerProbeAt) < ttl {
		ok := p.readerProbeOK
		p.readerProbeMu.Unlock()
		return ok
	}
	p.readerProbeMu.Unlock()

	ok := false
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.readerURL+"/healthz", nil)
	if err == nil {
		if resp, err := p.readerProbeCli.Do(req); err == nil {
			ok = resp.StatusCode == http.StatusOK
			_ = resp.Body.Close()
		}
	}
	p.readerProbeMu.Lock()
	p.readerProbeAt = time.Now()
	p.readerProbeOK = ok
	p.readerProbeMu.Unlock()
	return ok
}

func (p *Portal) readerRoute(w http.ResponseWriter, r *http.Request, u store.User) {
	if p.readerDisabled() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "newsreader is disabled"})
		return
	}
	if p.readerProxy != nil {
		p.readerProxy.ServeHTTP(w, r)
		return
	}
	p.reader(w, r, u)
}
