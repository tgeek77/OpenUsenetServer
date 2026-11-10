package admin

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"openusenet/internal/archive"
	"openusenet/internal/article"
	"openusenet/internal/auth"
	"openusenet/internal/config"
	"openusenet/internal/feed"
	"openusenet/internal/inbound"
	"openusenet/internal/inn"
	"openusenet/internal/inpaths"
	"openusenet/internal/isc"
	"openusenet/internal/nntp"
	"openusenet/internal/ops"
	"openusenet/internal/peerauth"
	"openusenet/internal/store"
)

//go:embed index.html
var indexHTML []byte

type Portal struct {
	cfg     config.Config
	st      store.Store
	mbox    *archive.MBox
	feeder  *feed.Feeder
	inpaths *inpaths.Logger
	ops     *ops.Controller
	signMu  sync.Mutex
	signer  *auth.Signer
	started time.Time
	jobsMu         sync.Mutex
	jobs           map[string]*store.ArchiveJob
	log            *log.Logger
	readerURL      string
	readerProxy    *httputil.ReverseProxy
	readerProbeCli *http.Client
	readerProbeMu  sync.Mutex
	readerProbeAt  time.Time
	readerProbeOK  bool
}

func New(cfg config.Config, st store.Store, mbox *archive.MBox, feeder *feed.Feeder, paths *inpaths.Logger, ctl *ops.Controller, lg *log.Logger) *Portal {
	if lg == nil {
		lg = log.Default()
	}
	if ctl == nil {
		ctl = ops.New()
	}
	p := &Portal{
		cfg: cfg, st: st, mbox: mbox, feeder: feeder, inpaths: paths, ops: ctl,
		started: time.Now().UTC(), jobs: map[string]*store.ArchiveJob{}, log: lg,
	}
	p.initReaderProxy()
	return p
}

func (p *Portal) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", p.page)
	mux.HandleFunc("/api/setup", p.setup)
	mux.HandleFunc("/api/login", p.login)
	mux.HandleFunc("/api/logout", p.logout)
	mux.HandleFunc("/api/me", p.me)
	mux.HandleFunc("/api/me/password", p.withAuth(p.changePassword, false))
	mux.HandleFunc("/api/group-bans", p.withAuth(p.groupBans, true))
	mux.HandleFunc("/api/status", p.withAuth(p.status, false))
	mux.HandleFunc("/api/groups", p.withAuth(p.groups, true))
	mux.HandleFunc("/api/articles", p.withAuth(p.articles, false))
	mux.HandleFunc("/api/article", p.withAuth(p.article, false))
	mux.HandleFunc("/api/isc", p.withAuth(p.isc, true))
	mux.HandleFunc("/api/users", p.withAuth(p.users, true))
	mux.HandleFunc("/api/config-backup", p.withAuth(p.configBackup, true))
	mux.HandleFunc("/api/peers", p.withAuth(p.peers, true))
	mux.HandleFunc("/api/peers/import-inn", p.withAuth(p.peersImportINN, true))
	mux.HandleFunc("/api/peers/our-side", p.withAuth(p.peersOurSide, true))
	mux.HandleFunc("/api/inpaths", p.withAuth(p.inpathsAPI, true))
	mux.HandleFunc("/api/mail/test", p.withAuth(p.mailTest, true))
	mux.HandleFunc("/api/mail", p.withAuth(p.mailAPI, true))
	mux.HandleFunc("/api/storage/test", p.withAuth(p.storageTest, true))
	mux.HandleFunc("/api/storage", p.withAuth(p.storageAPI, true))
	mux.HandleFunc("/api/moderators", p.withAuth(p.moderatorsAPI, true))
	mux.HandleFunc("/api/archive", p.withAuth(p.archiveAPI, true))
	mux.HandleFunc("/api/archive/import", p.withAuth(p.archiveImport, true))
	mux.HandleFunc("/api/archive/jobs", p.withAuth(p.archiveJobs, true))
	mux.HandleFunc("/api/alerts", p.withAuth(p.alerts, true))
	mux.HandleFunc("/api/ops", p.withAuth(p.opsAPI, true))
	mux.HandleFunc("/api/stats", p.withAuth(p.statsAPI, true))
	mux.HandleFunc("/api/stats/content", p.withAuth(p.readerContentStats, false))
	mux.HandleFunc("/api/stats/groups", p.withAuth(p.readerSearchGroups, false))
	mux.HandleFunc("/api/post", p.withAuth(p.readerPost, false))
	mux.HandleFunc("/api/reader/", p.withAuth(p.readerRoute, false))
	return mux
}

func (p *Portal) page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func (p *Portal) needsSetup(ctx context.Context) (bool, error) {
	n, err := p.st.CountUsers(ctx)
	return n == 0, err
}

func (p *Portal) currentUser(r *http.Request) (store.User, bool) {
	c, err := r.Cookie(auth.SessionCookie)
	if err != nil {
		return store.User{}, false
	}
	sg, err := p.signerFor(r.Context())
	if err != nil {
		return store.User{}, false
	}
	tok, ok := sg.Open(c.Value)
	if !ok {
		return store.User{}, false
	}
	u, err := p.st.GetUserByID(r.Context(), tok.UserID)
	if err != nil || u == nil || u.Disabled || u.SessionGen != tok.Gen {
		return store.User{}, false
	}
	return *u, true
}

func (p *Portal) signerFor(ctx context.Context) (*auth.Signer, error) {
	p.signMu.Lock()
	defer p.signMu.Unlock()
	if p.signer != nil {
		return p.signer, nil
	}
	secret, err := p.st.GetOrCreateSecret(ctx, "session")
	if err != nil {
		return nil, err
	}
	p.signer = auth.NewSigner([]byte(secret))
	return p.signer, nil
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (p *Portal) setSessionCookie(w http.ResponseWriter, r *http.Request, u store.User, remember bool) error {
	sg, err := p.signerFor(r.Context())
	if err != nil {
		return err
	}
	ttl := auth.SessionTTL
	if remember {
		ttl = auth.RememberTTL
	}
	exp := time.Now().Add(ttl)
	token, err := sg.Seal(u.ID, u.SessionGen, exp, remember)
	if err != nil {
		return err
	}
	c := &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	}
	if remember {
		c.MaxAge = int(ttl.Seconds())
		c.Expires = exp
	}
	http.SetCookie(w, c)
	return nil
}

func (p *Portal) cookieRemembers(r *http.Request) bool {
	c, err := r.Cookie(auth.SessionCookie)
	if err != nil {
		return false
	}
	sg, err := p.signerFor(r.Context())
	if err != nil {
		return false
	}
	tok, ok := sg.Open(c.Value)
	return ok && tok.Remember
}

type handlerFunc func(http.ResponseWriter, *http.Request, store.User)

func (p *Portal) withAuth(next handlerFunc, adminOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		need, err := p.needsSetup(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		if need {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "setup required", "setup": "1"})
			return
		}
		u, ok := p.currentUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		if u.MustChangePassword && r.URL.Path != "/api/me/password" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "password change required"})
			return
		}
		if adminOnly && !u.IsAdmin() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin required"})
			return
		}
		next(w, r, u)
	}
}

func (p *Portal) setup(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		need, err := p.needsSetup(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"needs_setup": need})
	case http.MethodPost:
		need, err := p.needsSetup(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		if !need {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "already set up"})
			return
		}
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		hash, err := auth.HashPassword(in.Password)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		u, err := p.st.CreateUser(r.Context(), store.User{
			Username: in.Username, PasswordHash: hash, Role: store.RoleAdmin, CanPost: true,
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		if err := p.setSessionCookie(w, r, *u, true); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": publicUser(*u)})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *Portal) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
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
	u, err := p.st.GetUser(r.Context(), in.Username)
	if err != nil {
		writeErr(w, err)
		return
	}
	if u == nil || u.Disabled || !auth.CheckPassword(u.PasswordHash, in.Password) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}
	if err := p.setSessionCookie(w, r, *u, in.Remember); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": publicUser(*u)})
}

func (p *Portal) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: auth.SessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r),
	})
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

func (p *Portal) me(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		need, err := p.needsSetup(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		u, ok := p.currentUser(r)
		writeJSON(w, http.StatusOK, map[string]any{
			"needs_setup":    need,
			"user":           publicUser(u),
			"logged_in":      ok,
			"hostname":       p.cfg.Server.Hostname,
			"can_post":       ok && u.MayPost(),
			"is_admin":       ok && u.IsAdmin(),
			"reader_enabled": p.readerAvailable(r.Context()),
		})
	case http.MethodPatch:
		u, ok := p.currentUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		if u.MustChangePassword {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "password change required"})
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
		if err := p.st.UpdateProfile(r.Context(), u.Username, name, email); err != nil {
			writeErr(w, err)
			return
		}
		u.DisplayName = name
		u.Email = email
		writeJSON(w, http.StatusOK, map[string]any{"user": publicUser(u)})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *Portal) changePassword(w http.ResponseWriter, r *http.Request, u store.User) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !auth.CheckPassword(u.PasswordHash, in.Current) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "current password is wrong"})
		return
	}
	hash, err := auth.HashPassword(in.New)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	nu, err := p.st.ChangePassword(r.Context(), u.Username, hash)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := p.setSessionCookie(w, r, *nu, p.cookieRemembers(r)); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": publicUser(*nu)})
}

func (p *Portal) groupBans(w http.ResponseWriter, r *http.Request, _ store.User) {
	switch r.Method {
	case http.MethodGet:
		list, err := p.st.ListGroupBans(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		if list == nil {
			list = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"patterns": list})
	case http.MethodPost:
		var in struct {
			Pattern string `json:"pattern"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := p.st.AddGroupBan(r.Context(), in.Pattern); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		res, err := p.purgeUnwanted(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": strings.TrimSpace(in.Pattern), "articles_removed": res.Articles,
		})
	case http.MethodDelete:
		pattern := r.URL.Query().Get("pattern")
		if err := p.st.DeleteGroupBan(r.Context(), pattern); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": pattern})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func publicUser(u store.User) map[string]any {
	if u.Username == "" {
		return nil
	}
	return map[string]any{
		"id": u.ID, "username": u.Username, "role": u.Role, "can_post": u.CanPost, "disabled": u.Disabled,
		"display_name": u.DisplayName, "email": u.Email, "must_change_password": u.MustChangePassword,
	}
}

func (p *Portal) status(w http.ResponseWriter, r *http.Request, _ store.User) {
	ctx := r.Context()
	ng, _ := p.st.CountGroups(ctx)
	na, _ := p.st.CountArticles(ctx)
	peers, _ := p.st.ListPeers(ctx)
	type peerStat struct {
		ID              int64  `json:"id"`
		Name            string `json:"name"`
		Host            string `json:"host"`
		IncomingHost    string `json:"incoming_host"`
		Port            int    `json:"port"`
		Up              bool   `json:"up"`
		Error           string `json:"error,omitempty"`
		Notes           string `json:"notes"`
		Enabled         bool   `json:"enabled"`
		HasIncomingPass bool   `json:"has_incoming_password"`
	}
	ps := make([]peerStat, 0, len(peers))
	for _, peer := range peers {
		st := peerStat{
			ID: peer.ID, Name: peer.Name, Host: peer.Host, IncomingHost: peer.IncomingHost,
			Port: peer.Port, Notes: peer.Notes, Enabled: peer.Enabled,
			HasIncomingPass: strings.TrimSpace(peer.IncomingPassword) != "",
		}
		if peer.Enabled {
			st.Up, st.Error = pingNNTP(peer.Addr(), 2*time.Second)
		}
		ps = append(ps, st)
	}
	peerHosts := store.PeerIHAVEHosts(peers)
	openAlerts, _ := p.st.ListGroupAlerts(ctx, store.AlertOpen)
	writeJSON(w, http.StatusOK, map[string]any{
		"software":        nntp.Software,
		"version":         nntp.Version,
		"hostname":        p.cfg.Server.Hostname,
		"pathhost":        p.cfg.Server.Pathhost,
		"organization":    p.cfg.Server.Organization,
		"listen_nntp":     p.cfg.Listen.NNTP,
		"listen_http":     p.cfg.Listen.HTTP,
		"listen_nntp_tls": p.cfg.Listen.NNTPTLS,
		"listen_http_tls": p.cfg.Listen.HTTPTLS,
		"started":         p.started.Format(time.RFC3339),
		"groups":          ng,
		"articles":        na,
		"peers":           peers,
		"peer_status":     ps,
		"feed":            p.feeder.Stats(),
		"feed_queue":      feedQueueStats(ctx, p.st),
		"postgres":        redactURL(p.cfg.Storage.Postgres),
		"mbox_dir":        p.cfg.Storage.MBoxDir,
		"export_dir":      p.cfg.Archive.ExportDir,
		"open_alerts":     len(openAlerts),
		"ops":             p.ops.Snapshot(),
		"retention": map[string]any{
			"default_live_days":         p.cfg.Retention.EffectiveDefaultLiveDays(),
			"flood_live_days":           p.cfg.Retention.FloodLiveDays,
			"history_days":              p.cfg.Retention.HistoryDays,
			"user_binary_posts_per_day": p.cfg.Retention.UserBinaryPostsPerDay,
		},
		"limits": map[string]any{
			"max_art_size":     p.cfg.Limits.MaxArtSize,
			"art_cutoff_days":  p.cfg.Limits.ArtCutoffDays,
			"remember_rejects": p.cfg.Limits.RememberRejects,
			"idle_seconds":     p.cfg.Limits.IdleSeconds,
		},
		"inbound": map[string]any{
			"open":              inbound.Open(p.cfg, peerHosts),
			"allow":             p.cfg.Inbound.Allow,
			"effective_allow":   inbound.EffectiveRules(p.cfg, peerHosts),
			"peer_hosts":        peerHosts,
			"require_peer_auth": p.cfg.Inbound.PeerAuthRequired(),
		},
		"cleanfeed": map[string]any{
			"enabled": p.cfg.Cleanfeed.Enabled,
			"mode":    p.cfg.Cleanfeed.Mode,
		},
		"archive_schedule": p.cfg.Archive.Schedule,
		"inpaths":          p.inpathsStatus(ctx),
		"our_side":         p.ourSideSnippets(inn.ExportOpts{}),
	})
}

func (p *Portal) groups(w http.ResponseWriter, r *http.Request, _ store.User) {
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query().Get("q")
		busy := r.URL.Query().Get("busy") != "0"
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		gs, err := p.st.SearchGroups(r.Context(), q, busy, limit)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"groups": gs})
	case http.MethodPost:
		var in struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Status      string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		in.Name = strings.TrimSpace(in.Name)
		if !article.ValidGroupName(in.Name) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid group name"})
			return
		}
		if in.Status == "" {
			in.Status = "y"
		}
		if err := p.st.EnsureGroup(r.Context(), in.Name, in.Description, in.Status); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": in.Name})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *Portal) articles(w http.ResponseWriter, r *http.Request, _ store.User) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	arts, err := p.st.RecentArticles(r.Context(), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	type row struct {
		MessageID  string `json:"message_id"`
		Subject    string `json:"subject"`
		From       string `json:"from"`
		Sender     string `json:"sender"`
		Newsgroups string `json:"newsgroups"`
		Date       string `json:"date"`
		StoredAt   string `json:"stored_at"`
		Xref       string `json:"xref"`
		Bytes      int    `json:"bytes"`
	}
	out := make([]row, 0, len(arts))
	for _, a := range arts {
		out = append(out, row{
			MessageID: a.MessageID, Subject: article.DecodeWords(a.Subject), From: article.DecodeWords(a.From), Sender: article.DecodeWords(a.From),
			Newsgroups: groupsFromXref(a.Xref), Date: a.Date,
			StoredAt: a.StoredAt.UTC().Format(time.RFC3339), Xref: a.Xref, Bytes: a.Bytes,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"articles": out})
}

func groupsFromXref(xref string) string {
	var groups []string
	for _, field := range strings.Fields(xref) {
		i := strings.LastIndex(field, ":")
		if i <= 0 {
			continue
		}
		num := field[i+1:]
		if num == "" || strings.IndexFunc(num, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			continue
		}
		groups = append(groups, field[:i])
	}
	return strings.Join(groups, ", ")
}

func (p *Portal) article(w http.ResponseWriter, r *http.Request, _ store.User) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	a, err := p.st.GetByMsgID(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if a == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message_id": a.MessageID,
		"headers":    article.DecodeHeaderBlock(a.Headers),
		"body":       article.DecodeBodyForDisplay(a.Headers, a.Body),
		"subject":    article.DecodeWords(a.Subject),
		"from":       article.DecodeWords(a.From),
	})
}

func (p *Portal) isc(w http.ResponseWriter, r *http.Request, _ store.User) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	groups, err := isc.Fetch(ctx, p.cfg.GroupsSource.ISCURL)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := p.st.EnsureGroups(ctx, groups); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"loaded": len(groups)})
}

func (p *Portal) users(w http.ResponseWriter, r *http.Request, me store.User) {
	switch r.Method {
	case http.MethodGet:
		us, err := p.st.ListUsers(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		out := make([]map[string]any, 0, len(us))
		for _, u := range us {
			out = append(out, publicUser(u))
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": out})
	case http.MethodPost:
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Role     string `json:"role"`
			CanPost  *bool  `json:"can_post"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		hash, err := auth.HashPassword(in.Password)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		canPost := true
		if in.CanPost != nil {
			canPost = *in.CanPost
		}
		role := in.Role
		if role == "" {
			role = store.RoleUser
		}
		u, err := p.st.CreateUser(r.Context(), store.User{
			Username: in.Username, PasswordHash: hash, Role: role, CanPost: canPost,
			MustChangePassword: true,
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"user": publicUser(*u)})
	case http.MethodPatch:
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Role     string `json:"role"`
			CanPost  *bool  `json:"can_post"`
			Disabled *bool  `json:"disabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		hash := ""
		if in.Password != "" {
			var err error
			hash, err = auth.HashPassword(in.Password)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if err := p.st.UpdateUser(r.Context(), in.Username, in.Role, in.CanPost, in.Disabled, hash); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": in.Username})
	case http.MethodDelete:
		user := r.URL.Query().Get("username")
		if user == me.Username {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot delete yourself"})
			return
		}
		if err := p.st.DeleteUser(r.Context(), user); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": user})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *Portal) peers(w http.ResponseWriter, r *http.Request, _ store.User) {
	switch r.Method {
	case http.MethodGet:
		if idStr := strings.TrimSpace(r.URL.Query().Get("id")); idStr != "" {
			id, err := strconv.ParseInt(idStr, 10, 64)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
				return
			}
			peer, err := p.st.GetPeer(r.Context(), id)
			if err != nil {
				writeErr(w, err)
				return
			}
			if peer == nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
				return
			}
			detail, err := p.peerDetail(r.Context(), *peer)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, detail)
			return
		}
		ps, err := p.st.ListPeers(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"peers": ps})
	case http.MethodPost:
		var in store.Peer
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		in.ID = 0
		peerauth.PreparePeer(p.cfg.Server.Pathhost, &in)
		created, err := p.st.CreatePeer(r.Context(), in)
		if err != nil {
			writeErr(w, err)
			return
		}
		detail, err := p.peerDetail(r.Context(), *created)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	case http.MethodPatch:
		var in store.Peer
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		peerauth.PreparePeer(p.cfg.Server.Pathhost, &in)
		peer, err := p.st.UpdatePeer(r.Context(), in)
		if err != nil {
			writeErr(w, err)
			return
		}
		detail, err := p.peerDetail(r.Context(), *peer)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	case http.MethodDelete:
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if err := p.st.DeletePeer(r.Context(), id); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func firstExclusion(pathToken string) string {
	pathToken = strings.TrimSpace(pathToken)
	if i := strings.Index(pathToken, ","); i >= 0 {
		pathToken = pathToken[:i]
	}
	return strings.TrimSpace(pathToken)
}

func (p *Portal) peerDetail(ctx context.Context, peer store.Peer) (map[string]any, error) {
	spec := peer.INNSpec()
	remote := firstExclusion(peer.PathToken)
	if remote == "" {
		remote = strings.TrimSpace(peer.IncomingHost)
	}
	if remote == "" {
		remote = peer.Host
	}
	derived := peerauth.PairPassword(p.cfg.Server.Pathhost, remote)
	derivedWarn := derived != "" && (strings.TrimSpace(peer.IncomingPassword) == derived || strings.TrimSpace(peer.OutgoingPassword) == derived)
	pass, err := p.peerSnippetPassword(ctx, peer)
	if err != nil {
		return nil, err
	}
	opts := inn.ExportOpts{RemotePathhost: remote, Password: pass}
	return map[string]any{
		"peer":                     peer,
		"snippets":                 inn.Snippets(spec),
		"our_side":                 p.ourSideSnippets(opts),
		"derived_password_warning": derivedWarn,
	}, nil
}

// peerSnippetPassword is the password the incoming.conf snippet asks the remote peer to
// require from us. It is the peer's outgoing password when one is set (what the feeder sends);
// otherwise a random secret created once per peer and stored, so the snippet shows the same
// value on every view and nobody can derive it.
func (p *Portal) peerSnippetPassword(ctx context.Context, peer store.Peer) (string, error) {
	if pw := strings.TrimSpace(peer.OutgoingPassword); pw != "" {
		return pw, nil
	}
	secret, err := p.st.GetOrCreateSecret(ctx, fmt.Sprintf("peer-password-%d", peer.ID))
	if err != nil {
		return "", err
	}
	if len(secret) > 32 {
		secret = secret[:32] // 16 random bytes in hex are plenty for a feed password
	}
	return secret, nil
}

func (p *Portal) ourSideSnippets(opts inn.ExportOpts) map[string]string {
	return inn.OurSide(p.cfg.Server.Hostname, p.cfg.Server.Pathhost, p.nntpPort(), opts)
}

func (p *Portal) peersOurSide(w http.ResponseWriter, r *http.Request, _ store.User) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	opts := inn.ExportOpts{}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	} else {
		q := r.URL.Query()
		opts.Patterns = q.Get("patterns")
		opts.Distributions = q.Get("distributions")
		opts.Flags = q.Get("flags")
		if portStr := q.Get("port"); portStr != "" {
			opts.Port, _ = strconv.Atoi(portStr)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hostname": p.cfg.Server.Hostname,
		"pathhost": p.cfg.Server.Pathhost,
		"port":     p.nntpPort(),
		"opts":     opts,
		"our_side": p.ourSideSnippets(opts),
	})
}

func feedQueueStats(ctx context.Context, st store.Store) store.FeedQueueStats {
	if st == nil {
		return store.FeedQueueStats{}
	}
	q, err := st.FeedQueueStats(ctx)
	if err != nil {
		return store.FeedQueueStats{}
	}
	return q
}

func (p *Portal) nntpPort() int {
	addr := strings.TrimSpace(p.cfg.Listen.NNTP)
	if addr == "" {
		return 119
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		if strings.HasPrefix(addr, ":") {
			portStr = strings.TrimPrefix(addr, ":")
		} else {
			return 119
		}
	}
	port, _ := strconv.Atoi(portStr)
	if port <= 0 {
		return 119
	}
	return port
}

func (p *Portal) peersImportINN(w http.ResponseWriter, r *http.Request, _ store.User) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Text     string `json:"text"`
		FileType string `json:"file_type"`
		PeerID   int64  `json:"peer_id"`
		Apply    bool   `json:"apply"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	fileType := strings.TrimSpace(in.FileType)
	if fileType == "" {
		fileType = "auto"
	}
	var spec *inn.Spec
	var warns, present []string
	switch strings.ToLower(fileType) {
	case "", "auto", "paste", "email":
		spec, warns, present = inn.ParsePaste(in.Text)
	default:
		spec, warns = inn.ParseFile(in.Text, fileType)
	}
	if spec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "parse failed", "warnings": warns})
		return
	}
	preview := store.PeerFromINNSpec(*spec)
	preview.Notes = strings.Join(warns, "; ")
	peerauth.PreparePeer(p.cfg.Server.Pathhost, &preview)

	if !in.Apply {
		writeJSON(w, http.StatusOK, map[string]any{
			"preview":  preview,
			"present":  present,
			"warnings": warns,
			"snippets": inn.Snippets(*spec),
		})
		return
	}

	var saved *store.Peer
	if in.PeerID > 0 {
		cur, err := p.st.GetPeer(r.Context(), in.PeerID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if cur == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "peer not found"})
			return
		}
		merged := cur.INNSpec()
		inn.MergeSpec(&merged, *spec)
		up := store.PeerFromINNSpec(merged)
		up.ID = cur.ID
		up.Enabled = cur.Enabled
		if strings.TrimSpace(up.IncomingPassword) == "" {
			up.IncomingPassword = cur.IncomingPassword
		}
		if strings.TrimSpace(up.OutgoingPassword) == "" {
			up.OutgoingPassword = cur.OutgoingPassword
		}
		peerauth.PreparePeer(p.cfg.Server.Pathhost, &up)
		if cur.Notes != "" && preview.Notes == "" {
			up.Notes = cur.Notes
		} else if preview.Notes != "" {
			up.Notes = strings.TrimSpace(cur.Notes + "; " + preview.Notes)
		}
		saved, err = p.st.UpdatePeer(r.Context(), up)
		if err != nil {
			writeErr(w, err)
			return
		}
	} else {
		created, err := p.st.CreatePeer(r.Context(), preview)
		if err != nil {
			writeErr(w, err)
			return
		}
		saved = created
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"peer":     saved,
		"warnings": warns,
		"snippets": inn.Snippets(saved.INNSpec()),
	})
}

func (p *Portal) archiveAPI(w http.ResponseWriter, r *http.Request, _ store.User) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Selector string `json:"selector"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Selector == "" {
		in.Selector = p.cfg.Archive.Groups
	}
	job := p.startArchiveJob(in.Selector)
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

const maxArchiveImportBytes = 512 << 20 // 512 MiB

func (p *Portal) archiveImport(w http.ResponseWriter, r *http.Request, _ store.User) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxArchiveImportBytes)
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "multipart: " + err.Error()})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	var headers []*multipart.FileHeader
	if r.MultipartForm != nil {
		headers = append(headers, r.MultipartForm.File["files"]...)
		headers = append(headers, r.MultipartForm.File["file"]...)
	}
	if len(headers) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no files (form field: files)"})
		return
	}
	group := strings.TrimSpace(r.FormValue("group"))
	restrict := formTruthy(r.FormValue("restrict_group"))
	spool := formTruthy(r.FormValue("spool"))
	createGroups := true
	if v := r.FormValue("create_groups"); v != "" {
		createGroups = formTruthy(v)
	}
	if restrict && group == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "restrict_group requires group"})
		return
	}
	dir, err := os.MkdirTemp("", "ous-import-*")
	if err != nil {
		writeErr(w, err)
		return
	}
	var paths []string
	var names []string
	for _, fh := range headers {
		name := filepath.Base(fh.Filename)
		if name == "" || name == "." || name == ".." {
			_ = os.RemoveAll(dir)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid filename"})
			return
		}
		dst := filepath.Join(dir, name)
		if err := saveUpload(fh, dst); err != nil {
			_ = os.RemoveAll(dir)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": name + ": " + err.Error()})
			return
		}
		paths = append(paths, dst)
		names = append(names, name)
	}
	opt := archive.ImportOpts{
		Group:         group,
		RestrictGroup: restrict,
		CreateGroups:  createGroups,
		Hostname:      p.cfg.Server.Hostname,
	}
	if spool {
		opt.Spool = p.mbox
	}
	job := p.startImportJob(names, paths, dir, opt)
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func saveUpload(fh *multipart.FileHeader, dst string) error {
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, src)
	return err
}

func formTruthy(v string) bool {
	v = strings.TrimSpace(strings.ToLower(v))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func (p *Portal) archiveJobs(w http.ResponseWriter, r *http.Request, _ store.User) {
	p.jobsMu.Lock()
	defer p.jobsMu.Unlock()
	out := make([]*store.ArchiveJob, 0, len(p.jobs))
	for _, j := range p.jobs {
		cp := *j
		out = append(out, &cp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

func (p *Portal) startArchiveJob(selector string) *store.ArchiveJob {
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	job := &store.ArchiveJob{
		ID: id, Kind: "export", Status: "running", Selector: selector,
		Dir: p.cfg.Archive.ExportDir, Started: time.Now().UTC(),
	}
	p.jobsMu.Lock()
	p.jobs[id] = job
	cp := *job
	p.jobsMu.Unlock()
	go func() {
		res, err := archive.Export(context.Background(), p.st, p.cfg.Archive.ExportDir, selector)
		p.jobsMu.Lock()
		defer p.jobsMu.Unlock()
		job.Finished = time.Now().UTC()
		if err != nil {
			job.Status = "error"
			job.Error = err.Error()
			return
		}
		job.Status = "done"
		job.Dir = res.Dir
		job.Files = res.Files
		job.Groups = res.Groups
		job.Articles = res.Articles
		_ = archive.PruneOldExports(p.cfg.Archive.ExportDir, p.cfg.Archive.RetainGens)
	}()
	return &cp
}

func (p *Portal) startImportJob(names, paths []string, workDir string, opt archive.ImportOpts) *store.ArchiveJob {
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	job := &store.ArchiveJob{
		ID: id, Kind: "import", Status: "running",
		Selector: strings.Join(names, ", "),
		Files:    names,
		Dir:      workDir,
		Started:  time.Now().UTC(),
	}
	p.jobsMu.Lock()
	p.jobs[id] = job
	cp := *job
	p.jobsMu.Unlock()
	go func() {
		defer func() { _ = os.RemoveAll(workDir) }()
		ctx := context.Background()
		var total archive.ImportResult
		total.Groups = map[string]int{}
		var firstErr error
		for i, path := range paths {
			fileOpt := opt
			if fileOpt.Group == "" {
				fileOpt.Group = archive.GroupFromMBoxPath(names[i])
			}
			res, err := archive.ImportFile(ctx, p.st, path, fileOpt)
			if err != nil {
				firstErr = fmt.Errorf("%s: %w", names[i], err)
				break
			}
			total.Scanned += res.Scanned
			total.Imported += res.Imported
			total.Duplicates += res.Duplicates
			total.Skipped += res.Skipped
			for g, n := range res.Groups {
				total.Groups[g] += n
			}
		}
		p.jobsMu.Lock()
		defer p.jobsMu.Unlock()
		job.Finished = time.Now().UTC()
		job.Scanned = total.Scanned
		job.Imported = total.Imported
		job.Duplicates = total.Duplicates
		job.Skipped = total.Skipped
		job.Articles = total.Imported
		job.Groups = len(total.Groups)
		if firstErr != nil {
			job.Status = "error"
			job.Error = firstErr.Error()
			return
		}
		job.Status = "done"
		job.Dir = ""
	}()
	return &cp
}

func pingNNTP(addr string, timeout time.Duration) (bool, string) {
	d := net.Dialer{Timeout: timeout}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return false, err.Error()
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(timeout))
	buf := make([]byte, 256)
	n, err := c.Read(buf)
	if err != nil {
		return false, err.Error()
	}
	line := string(buf[:n])
	if len(line) < 3 || (line[:3] != "200" && line[:3] != "201") {
		return false, strings.TrimSpace(line)
	}
	_, _ = c.Write([]byte("QUIT\r\n"))
	return true, ""
}

func redactURL(s string) string {
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok {
		return s
	}
	userinfo, host, ok := strings.Cut(rest, "@")
	if !ok {
		return s
	}
	user, _, hasPass := strings.Cut(userinfo, ":")
	if hasPass {
		userinfo = user + ":"
	}
	return scheme + "://" + userinfo + "@" + host
}

func (p *Portal) purgeUnwanted(ctx context.Context) (store.PurgeResult, error) {
	res, err := p.st.PurgeUnwantedArticles(ctx)
	if err != nil {
		return res, err
	}
	if p.mbox != nil {
		if err := p.mbox.Scrub(res.Groups, res.CrosspostGroups, res.MessageIDs); err != nil && p.log != nil {
			p.log.Printf("mbox purge: %v", err)
		}
	}
	if res.Articles > 0 && p.log != nil {
		p.log.Printf("purged %d articles from blocked or ignored groups", res.Articles)
	}
	return res, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

func (p *Portal) alerts(w http.ResponseWriter, r *http.Request, _ store.User) {
	switch r.Method {
	case http.MethodGet:
		status := r.URL.Query().Get("status")
		if status == "" {
			status = store.AlertOpen
		}
		list, err := p.st.ListGroupAlerts(r.Context(), status)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"alerts": list})
	case http.MethodPost:
		var in struct {
			ID     int64  `json:"id"`
			Action string `json:"action"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if in.ID <= 0 || strings.TrimSpace(in.Action) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id and action required"})
			return
		}
		if err := p.st.ResolveGroupAlert(r.Context(), in.ID, in.Action); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		removed := 0
		if strings.EqualFold(strings.TrimSpace(in.Action), "block") {
			res, err := p.purgeUnwanted(r.Context())
			if err != nil {
				writeErr(w, err)
				return
			}
			removed = res.Articles
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "articles_removed": removed})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
