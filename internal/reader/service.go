package reader

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"openusenet/internal/article"
	"openusenet/internal/auth"
	"openusenet/internal/store"
)

//go:embed index.html
var readerHTML []byte

const standaloneCookie = "ous_reader_session"

// Service serves the web newsreader HTTP API and standalone UI.
// It runs in either paired mode (backed by OpenUsenetServer's PostgreSQL + POST endpoint)
// or standalone mode (backed by any remote NNTP server + local JSON state).
type Service struct {
	paired bool

	// Paired mode fields:
	st        store.Store
	serverURL string
	hostname  string
	httpCli   *http.Client

	// Standalone mode fields:
	state    *StandaloneState
	nntpCli  *NNTPClient
	authUser string
	authPass string

	signMu sync.Mutex
	signer *auth.Signer
	log    *log.Logger
}

// NewPaired creates a reader service backed by OpenUsenetServer's store and HTTP posting endpoint.
func NewPaired(st store.Store, serverURL, hostname string, lg *log.Logger) *Service {
	if lg == nil {
		lg = log.Default()
	}
	return &Service{
		paired:    true,
		st:        st,
		serverURL: strings.TrimRight(strings.TrimSpace(serverURL), "/"),
		hostname:  strings.TrimSpace(hostname),
		httpCli:   &http.Client{Timeout: 30 * time.Second},
		log:       lg,
	}
}

// NewStandalone creates a standalone web newsreader talking to any NNTP server.
func NewStandalone(state *StandaloneState, authUser, authPass string, lg *log.Logger) *Service {
	if lg == nil {
		lg = log.Default()
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &Service{
		paired:   false,
		state:    state,
		nntpCli:  NewNNTPClient(),
		authUser: strings.TrimSpace(authUser),
		authPass: authPass,
		signer:   auth.NewSigner(key),
		log:      lg,
	}
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.page)
	mux.HandleFunc("/healthz", s.healthz)
	mux.HandleFunc("/api/me", s.me)
	mux.HandleFunc("/api/login", s.login)
	mux.HandleFunc("/api/logout", s.logout)
	mux.HandleFunc("/api/server", s.serverAPI)
	mux.HandleFunc("/api/server/test", s.serverTestAPI)
	mux.HandleFunc("/api/reader/", s.readerAPI)
	return mux
}

func (s *Service) page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(readerHTML)
}

func (s *Service) healthz(w http.ResponseWriter, _ *http.Request) {
	mode := "standalone"
	if s.paired {
		mode = "paired"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode})
}

func (s *Service) pairedSigner(ctx context.Context) (*auth.Signer, error) {
	s.signMu.Lock()
	defer s.signMu.Unlock()
	if s.signer != nil {
		return s.signer, nil
	}
	secret, err := s.st.GetOrCreateSecret(ctx, "session")
	if err != nil {
		return nil, err
	}
	s.signer = auth.NewSigner([]byte(secret))
	return s.signer, nil
}

func (s *Service) pairedUser(r *http.Request) (store.User, bool) {
	c, err := r.Cookie(auth.SessionCookie)
	if err != nil {
		return store.User{}, false
	}
	sg, err := s.pairedSigner(r.Context())
	if err != nil {
		return store.User{}, false
	}
	tok, ok := sg.Open(c.Value)
	if !ok {
		return store.User{}, false
	}
	u, err := s.st.GetUserByID(r.Context(), tok.UserID)
	if err != nil || u == nil || u.Disabled || u.SessionGen != tok.Gen {
		return store.User{}, false
	}
	return *u, true
}

func (s *Service) standaloneAuthRequired() bool {
	return !s.paired && s.authUser != "" && s.authPass != ""
}

func (s *Service) standaloneLoggedIn(r *http.Request) bool {
	if !s.standaloneAuthRequired() {
		return true
	}
	c, err := r.Cookie(standaloneCookie)
	if err != nil {
		return false
	}
	tok, ok := s.signer.Open(c.Value)
	return ok && tok.UserID == 1
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	if s.paired {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sign in through OpenUsenetServer"})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.standaloneAuthRequired() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	uOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(in.Username)), []byte(s.authUser)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(in.Password), []byte(s.authPass)) == 1
	if !uOK || !pOK {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	ttl := auth.SessionTTL
	if in.Remember {
		ttl = auth.RememberTTL
	}
	exp := time.Now().Add(ttl)
	tok, err := s.signer.Seal(1, 0, exp, in.Remember)
	if err != nil {
		writeErr(w, err)
		return
	}
	c := &http.Cookie{
		Name:     standaloneCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	}
	if in.Remember {
		c.MaxAge = int(ttl.Seconds())
		c.Expires = exp
	}
	http.SetCookie(w, c)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) logout(w http.ResponseWriter, r *http.Request) {
	name := standaloneCookie
	if s.paired {
		name = auth.SessionCookie
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r),
	})
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

func (s *Service) me(w http.ResponseWriter, r *http.Request) {
	if s.paired {
		s.mePaired(w, r)
		return
	}
	s.meStandalone(w, r)
}

func (s *Service) mePaired(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pairedUser(r)
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"mode":              "paired",
			"logged_in":         ok,
			"auth_required":     true,
			"server_configured": true,
			"hostname":          s.hostname,
			"can_post":          ok && u.MayPost(),
			"server_url":        s.serverURL,
			"user": map[string]any{
				"username":     u.Username,
				"display_name": u.DisplayName,
				"email":        u.Email,
				"role":         u.Role,
			},
		})
	case http.MethodPatch:
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		var in struct {
			DisplayName string `json:"display_name"`
			Email       string `json:"email"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		name := strings.TrimSpace(in.DisplayName)
		email := strings.TrimSpace(in.Email)
		if strings.ContainsAny(name, "\r\n") || strings.ContainsAny(email, "\r\n \t") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name and email must be a single line"})
			return
		}
		if email != "" && !strings.Contains(email, "@") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email must contain @"})
			return
		}
		if err := s.st.UpdateProfile(r.Context(), u.Username, name, email); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"user": map[string]any{
				"username":     u.Username,
				"display_name": name,
				"email":        email,
				"role":         u.Role,
			},
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Service) meStandalone(w http.ResponseWriter, r *http.Request) {
	loggedIn := s.standaloneLoggedIn(r)
	switch r.Method {
	case http.MethodGet:
		name, email := s.state.Identity()
		srv := s.state.Server()
		writeJSON(w, http.StatusOK, map[string]any{
			"mode":              "standalone",
			"logged_in":         loggedIn,
			"auth_required":     s.standaloneAuthRequired(),
			"server_configured": srv.Host != "",
			"hostname":          srv.Host,
			"can_post":          true,
			"user": map[string]any{
				"username":     s.authUser,
				"display_name": name,
				"email":        email,
				"role":         "reader",
			},
		})
	case http.MethodPatch:
		if !loggedIn {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		var in struct {
			DisplayName string `json:"display_name"`
			Email       string `json:"email"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		name := strings.TrimSpace(in.DisplayName)
		email := strings.TrimSpace(in.Email)
		if strings.ContainsAny(name, "\r\n") || strings.ContainsAny(email, "\r\n \t") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name and email must be a single line"})
			return
		}
		if email != "" && !strings.Contains(email, "@") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email must contain @"})
			return
		}
		if err := s.state.SaveIdentity(name, email); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"user": map[string]any{
				"username":     s.authUser,
				"display_name": name,
				"email":        email,
				"role":         "reader",
			},
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Service) serverAPI(w http.ResponseWriter, r *http.Request) {
	if s.paired {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "managed by OpenUsenetServer"})
		return
	}
	if !s.standaloneLoggedIn(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		cfg := s.state.Server()
		writeJSON(w, http.StatusOK, map[string]any{
			"host":         cfg.Host,
			"port":         cfg.Port,
			"tls":          cfg.TLS,
			"username":     cfg.Username,
			"password_set": cfg.Password != "",
		})
	case http.MethodPut:
		var in struct {
			Host          string `json:"host"`
			Port          int    `json:"port"`
			TLS           string `json:"tls"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			ClearPassword bool   `json:"clear_password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		saved, err := s.state.SaveServer(ServerConfig{
			Host: in.Host, Port: in.Port, TLS: in.TLS,
			Username: in.Username, Password: in.Password,
		}, in.ClearPassword)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.nntpCli.InvalidateCache()
		writeJSON(w, http.StatusOK, map[string]any{
			"host":         saved.Host,
			"port":         saved.Port,
			"tls":          saved.TLS,
			"username":     saved.Username,
			"password_set": saved.Password != "",
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Service) serverTestAPI(w http.ResponseWriter, r *http.Request) {
	if s.paired {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "managed by OpenUsenetServer"})
		return
	}
	if !s.standaloneLoggedIn(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Host          string `json:"host"`
		Port          int    `json:"port"`
		TLS           string `json:"tls"`
		Username      string `json:"username"`
		Password      string `json:"password"`
		ClearPassword bool   `json:"clear_password"`
	}
	cfg := s.state.Server()
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&in); err == nil && strings.TrimSpace(in.Host) != "" {
			prevPass := cfg.Password
			cfg = ServerConfig{
				Host: in.Host, Port: in.Port, TLS: in.TLS,
				Username: in.Username, Password: in.Password,
			}.Normalize()
			if cfg.Password == "" && !in.ClearPassword {
				cfg.Password = prevPass
			}
		}
	}
	canPost, err := s.nntpCli.Test(r.Context(), cfg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "can_post": canPost})
}

func (s *Service) readerAPI(w http.ResponseWriter, r *http.Request) {
	if s.paired {
		u, ok := s.pairedUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		if u.MustChangePassword {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "password change required"})
			return
		}
		s.handlePairedReader(w, r, u)
		return
	}
	if !s.standaloneLoggedIn(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	s.handleStandaloneReader(w, r)
}

// --- Paired mode handlers (PostgreSQL + OpenUsenetServer /api/post) ---

func (s *Service) handlePairedReader(w http.ResponseWriter, r *http.Request, u store.User) {
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/reader"), "/")
	if path == "" {
		path = "/"
	}
	switch {
	case path == "/subscriptions" && r.Method == http.MethodGet:
		subs, err := s.st.ListSubscriptions(r.Context(), u.ID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if subs == nil {
			subs = []store.Subscription{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"subscriptions": subs})
	case path == "/subscriptions" && r.Method == http.MethodPost:
		var in struct {
			Group string `json:"group"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := s.st.Subscribe(r.Context(), u.ID, in.Group); err != nil {
			if errors.Is(err, store.ErrNoGroup) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
				return
			}
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": in.Group})
	case path == "/subscriptions" && r.Method == http.MethodDelete:
		group := r.URL.Query().Get("group")
		if err := s.st.Unsubscribe(r.Context(), u.ID, group); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": group})
	case path == "/groups" && r.Method == http.MethodGet:
		q := r.URL.Query().Get("q")
		busy := r.URL.Query().Get("busy") == "1"
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		gs, err := s.st.SearchGroups(r.Context(), q, busy, limit)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"groups": gs})
	case path == "/search" && r.Method == http.MethodGet:
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSON(w, http.StatusOK, map[string]any{"hits": []any{}, "q": q})
			return
		}
		group := strings.TrimSpace(r.URL.Query().Get("group"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		hits, err := s.st.SearchArticles(r.Context(), q, group, limit, offset)
		if err != nil {
			writeErr(w, err)
			return
		}
		if hits == nil {
			hits = []store.ArticleSearchHit{}
		}
		for i := range hits {
			hits[i].Subject = article.DecodeWords(hits[i].Subject)
			hits[i].From = article.DecodeWords(hits[i].From)
		}
		writeJSON(w, http.StatusOK, map[string]any{"hits": hits, "q": q, "group": group})
	case path == "/stats" && r.Method == http.MethodGet:
		st, err := s.st.ContentStats(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	case path == "/post" && r.Method == http.MethodPost:
		s.pairedForwardPost(w, r)
	case strings.HasPrefix(path, "/groups/"):
		s.pairedGroupPath(w, r, u, strings.TrimPrefix(path, "/groups/"))
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (s *Service) pairedForwardPost(w http.ResponseWriter, r *http.Request) {
	if s.serverURL == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "OPENUSENET_URL is not configured for posting"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.serverURL+"/api/post", bytes.NewReader(body))
	if err != nil {
		writeErr(w, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie := r.Header.Get("Cookie"); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := s.httpCli.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "OpenUsenetServer unavailable: " + err.Error()})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *Service) pairedGroupPath(w http.ResponseWriter, r *http.Request, u store.User, rest string) {
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	name := parts[0]
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		g, err := s.st.GetGroup(r.Context(), name)
		if err != nil {
			writeErr(w, err)
			return
		}
		if g == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
			return
		}
		last, err := s.st.GetReadState(r.Context(), u.ID, name)
		if err != nil {
			writeErr(w, err)
			return
		}
		unread := int64(0)
		if g.High > last {
			unread = g.High - last
		}
		writeJSON(w, http.StatusOK, map[string]any{"group": g, "last_read_num": last, "unread": unread})
		return
	}
	switch parts[1] {
	case "overview":
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		g, err := s.st.GetGroup(r.Context(), name)
		if err != nil {
			writeErr(w, err)
			return
		}
		if g == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
			return
		}
		lo, _ := strconv.ParseInt(r.URL.Query().Get("lo"), 10, 64)
		hi, _ := strconv.ParseInt(r.URL.Query().Get("hi"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 500
		}
		if limit > 2000 {
			limit = 2000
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
		rows, err := s.st.Overview(r.Context(), name, lo, hi)
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(rows) > limit {
			rows = rows[len(rows)-limit:]
		}
		for i := range rows {
			rows[i].Subject = article.DecodeWords(rows[i].Subject)
			rows[i].From = article.DecodeWords(rows[i].From)
		}
		last, _ := s.st.GetReadState(r.Context(), u.ID, name)
		writeJSON(w, http.StatusOK, map[string]any{
			"group": name, "low": g.Low, "high": g.High, "last_read_num": last,
			"overview": rows,
		})
	case "article":
		if r.Method != http.MethodGet || len(parts) < 3 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "article number required"})
			return
		}
		num, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad article number"})
			return
		}
		a, err := s.st.GetByNumber(r.Context(), name, num)
		if err != nil {
			writeErr(w, err)
			return
		}
		if a == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		next, _ := s.st.Next(r.Context(), name, num)
		prev, _ := s.st.Prev(r.Context(), name, num)
		var nextNum, prevNum int64
		if next != nil {
			nextNum = next.Num
		}
		if prev != nil {
			prevNum = prev.Num
		}
		_ = s.st.SetReadState(r.Context(), u.ID, name, num)
		writeJSON(w, http.StatusOK, ArticleDetail{
			Group:      name,
			Num:        a.Num,
			MessageID:  a.MessageID,
			Subject:    article.DecodeWords(a.Subject),
			From:       article.DecodeWords(a.From),
			Date:       a.Date,
			References: a.Refs,
			Headers:    article.DecodeHeaderBlock(a.Headers),
			Body:       article.DecodeBodyForDisplay(a.Headers, a.Body),
			Next:       nextNum,
			Prev:       prevNum,
		})
	case "read":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Through *int64 `json:"through"`
			All     bool   `json:"all"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		var through int64
		if in.All {
			g, err := s.st.GetGroup(r.Context(), name)
			if err != nil {
				writeErr(w, err)
				return
			}
			if g == nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
				return
			}
			through = g.High
		} else if in.Through != nil {
			through = *in.Through
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "through or all required"})
			return
		}
		if err := s.st.SetReadState(r.Context(), u.ID, name, through); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "last_read_num": through})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// --- Standalone mode handlers (remote NNTP server + local JSON state) ---

func (s *Service) handleStandaloneReader(w http.ResponseWriter, r *http.Request) {
	cfg := s.state.Server()
	if cfg.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "configure an NNTP server in Settings first"})
		return
	}
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/reader"), "/")
	if path == "" {
		path = "/"
	}
	switch {
	case path == "/subscriptions" && r.Method == http.MethodGet:
		names := s.state.Subscriptions()
		subs := make([]store.Subscription, 0, len(names))
		for _, name := range names {
			sub := store.Subscription{GroupName: name, LastReadNum: s.state.GetReadState(name)}
			if g, err := s.nntpCli.Group(r.Context(), cfg, name); err == nil && g != nil {
				sub.Low = g.Low
				sub.High = g.High
				sub.Count = g.Count
				if g.High > sub.LastReadNum {
					sub.Unread = g.High - sub.LastReadNum
				}
			}
			subs = append(subs, sub)
		}
		writeJSON(w, http.StatusOK, map[string]any{"subscriptions": subs})
	case path == "/subscriptions" && r.Method == http.MethodPost:
		var in struct {
			Group string `json:"group"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if _, err := s.nntpCli.Group(r.Context(), cfg, in.Group); err != nil {
			if errors.Is(err, store.ErrNoGroup) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if err := s.state.Subscribe(in.Group); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": in.Group})
	case path == "/subscriptions" && r.Method == http.MethodDelete:
		group := r.URL.Query().Get("group")
		if err := s.state.Unsubscribe(group); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": group})
	case path == "/groups" && r.Method == http.MethodGet:
		q := r.URL.Query().Get("q")
		busy := r.URL.Query().Get("busy") == "1"
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		gs, err := s.nntpCli.SearchGroups(r.Context(), cfg, q, busy, limit)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"groups": gs})
	case path == "/search" && r.Method == http.MethodGet:
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		group := strings.TrimSpace(r.URL.Query().Get("group"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		hits := s.nntpCli.SearchCached(q, group, limit)
		if hits == nil {
			hits = []store.ArticleSearchHit{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"hits": hits, "q": q, "group": group})
	case path == "/post" && r.Method == http.MethodPost:
		var in PostInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if strings.TrimSpace(in.From) == "" {
			name, email := s.state.Identity()
			if name != "" && email != "" {
				in.From = name + " <" + email + ">"
			} else if email != "" {
				in.From = email
			}
		}
		msgid, err := s.nntpCli.Post(r.Context(), cfg, in)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"message_id": msgid})
	case strings.HasPrefix(path, "/groups/"):
		s.standaloneGroupPath(w, r, cfg, strings.TrimPrefix(path, "/groups/"))
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (s *Service) standaloneGroupPath(w http.ResponseWriter, r *http.Request, cfg ServerConfig, rest string) {
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	name := parts[0]
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		g, err := s.nntpCli.Group(r.Context(), cfg, name)
		if err != nil {
			if errors.Is(err, store.ErrNoGroup) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		last := s.state.GetReadState(name)
		unread := int64(0)
		if g.High > last {
			unread = g.High - last
		}
		writeJSON(w, http.StatusOK, map[string]any{"group": g, "last_read_num": last, "unread": unread})
		return
	}
	switch parts[1] {
	case "overview":
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		lo, _ := strconv.ParseInt(r.URL.Query().Get("lo"), 10, 64)
		hi, _ := strconv.ParseInt(r.URL.Query().Get("hi"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		g, rows, err := s.nntpCli.Overview(r.Context(), cfg, name, lo, hi, limit)
		if err != nil {
			if errors.Is(err, store.ErrNoGroup) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "group not found"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		last := s.state.GetReadState(name)
		writeJSON(w, http.StatusOK, map[string]any{
			"group": name, "low": g.Low, "high": g.High, "last_read_num": last,
			"overview": rows,
		})
	case "article":
		if r.Method != http.MethodGet || len(parts) < 3 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "article number required"})
			return
		}
		num, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad article number"})
			return
		}
		det, err := s.nntpCli.Article(r.Context(), cfg, name, num)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if det == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		_ = s.state.SetReadState(name, num)
		writeJSON(w, http.StatusOK, det)
	case "read":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Through *int64 `json:"through"`
			All     bool   `json:"all"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		var through int64
		if in.All {
			g, err := s.nntpCli.Group(r.Context(), cfg, name)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			through = g.High
		} else if in.Through != nil {
			through = *in.Through
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "through or all required"})
			return
		}
		if err := s.state.SetReadState(name, through); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "last_read_num": through})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}
