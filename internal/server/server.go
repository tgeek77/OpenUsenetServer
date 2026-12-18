package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"openusenet/internal/admin"
	"openusenet/internal/archive"
	"openusenet/internal/auth"
	"openusenet/internal/config"
	controlmsg "openusenet/internal/control"
	"openusenet/internal/feed"
	"openusenet/internal/inpaths"
	"openusenet/internal/mail"
	"openusenet/internal/nntp"
	"openusenet/internal/ops"
	"openusenet/internal/peerauth"
	"openusenet/internal/store"
)

type Server struct {
	cfg     config.Config
	st      store.Store
	mbox    *archive.MBox
	lnMu    sync.Mutex
	ln      net.Listener
	httpLn  net.Listener
	log     *log.Logger
	feeder  *feed.Feeder
	inpaths *inpaths.Logger
	ops     *ops.Controller
}

func New(cfg config.Config, st store.Store, mbox *archive.MBox, lg *log.Logger) *Server {
	if lg == nil {
		lg = log.Default()
	}
	ctl := ops.New()
	s := &Server{cfg: cfg, st: st, mbox: mbox, log: lg, feeder: feed.New(cfg, st, feed.RequirePathIdentity(cfg, st, lg), lg), ops: ctl}
	if !cfg.Watchdog.IsEnabled() {
		ctl.SetWatchdogEnabled(false)
	}
	if cfg.InpathsEnabled() {
		pl, err := inpaths.NewLogger(cfg.InpathsDir())
		if err != nil {
			s.log.Printf("inpaths: %v", err)
		} else {
			s.inpaths = pl
		}
	}
	return s
}

func (s *Server) ListenAndServe(ctx context.Context) error {
	if err := s.checkPathIdentity(ctx); err != nil {
		return err
	}
	if err := controlmsg.SeedBuiltinGroups(ctx, s.st); err != nil {
		return fmt.Errorf("seed control groups: %w", err)
	}
	if err := SeedPeers(ctx, s.st, s.cfg); err != nil {
		return err
	}
	if err := peerauth.EnsurePasswords(ctx, s.st, s.cfg.Server.Pathhost); err != nil {
		return err
	}
	if err := BootstrapAdmin(ctx, s.st, s.log); err != nil {
		return err
	}
	if err := s.purgeUnwanted(ctx); err != nil {
		return err
	}
	go s.runArchiveSchedule(ctx)
	go s.runInpathsSchedule(ctx)
	go s.runExpireSchedule(ctx)
	go s.feeder.RunWorker(ctx)
	go ops.NewWatchdog(s.cfg.Watchdog, s.ops, s.st, s.cfg.Storage.MBoxDir, s.log).Run(ctx)
	if err := s.serveHTTP(ctx); err != nil {
		return err
	}
	if err := s.serveNNTPTLS(ctx); err != nil {
		return err
	}
	addr := config.NormalizeListen(s.cfg.Listen.NNTP)
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	s.lnMu.Lock()
	s.ln = ln
	s.lnMu.Unlock()
	s.log.Printf("nntp listening on %s (hostname %s)", ln.Addr(), s.cfg.Server.Hostname)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			s.log.Printf("accept: %v", err)
			continue
		}
		go func(c net.Conn) {
			nc := nntp.NewConn(c, s.cfg.Idle())
			nntp.Serve(nc, s.st, s.mbox, s.cfg, s.log, s.feeder, s.inpaths, s.ops)
		}(c)
	}
}

func (s *Server) serveHTTP(ctx context.Context) error {
	handler := admin.New(s.cfg, s.st, s.mbox, s.feeder, s.inpaths, s.ops, s.log).Handler()
	if err := s.listenHTTP(ctx, s.cfg.Listen.HTTP, false, handler); err != nil {
		return err
	}
	return s.listenHTTP(ctx, s.cfg.Listen.HTTPTLS, true, handler)
}

func (s *Server) listenHTTP(ctx context.Context, addr string, useTLS bool, handler http.Handler) error {
	addr = strings.TrimSpace(addr)
	if addr == "" || addr == "-" {
		return nil
	}
	if useTLS && !s.cfg.TLS.Enabled() {
		return fmt.Errorf("listen.http_tls set but tls.cert_file/key_file missing")
	}
	addr = config.NormalizeListen(addr)
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen http %s: %w", addr, err)
	}
	if useTLS {
		cert, err := tls.LoadX509KeyPair(s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("tls load: %w", err)
		}
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	}
	if s.httpLn == nil {
		s.httpLn = ln
	}
	hs := &http.Server{Handler: handler}
	kind := "http"
	if useTLS {
		kind = "https"
	}
	s.log.Printf("admin %s listening on %s", kind, ln.Addr())
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = hs.Shutdown(c)
	}()
	go func() {
		if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.log.Printf("http: %v", err)
		}
	}()
	return nil
}

func (s *Server) serveNNTPTLS(ctx context.Context) error {
	addr := strings.TrimSpace(s.cfg.Listen.NNTPTLS)
	if addr == "" || addr == "-" {
		return nil
	}
	if !s.cfg.TLS.Enabled() {
		return fmt.Errorf("listen.nntp_tls set but tls.cert_file/key_file missing")
	}
	addr = config.NormalizeListen(addr)
	cert, err := tls.LoadX509KeyPair(s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
	if err != nil {
		return fmt.Errorf("tls load: %w", err)
	}
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen nntp tls %s: %w", addr, err)
	}
	tl := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	s.log.Printf("nntp tls listening on %s", tl.Addr())
	go func() {
		<-ctx.Done()
		_ = tl.Close()
	}()
	go func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				s.log.Printf("nntp tls accept: %v", err)
				continue
			}
			go func(c net.Conn) {
				nc := nntp.NewConn(c, s.cfg.Idle())
				nntp.Serve(nc, s.st, s.mbox, s.cfg, s.log, s.feeder, s.inpaths, s.ops)
			}(c)
		}
	}()
	return nil
}

func (s *Server) runArchiveSchedule(ctx context.Context) {
	sched := strings.ToLower(strings.TrimSpace(s.cfg.Archive.Schedule))
	var every time.Duration
	switch sched {
	case "daily":
		every = 24 * time.Hour
	case "weekly":
		every = 7 * 24 * time.Hour
	default:
		return
	}
	s.log.Printf("archive schedule %s (every %s)", sched, every)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			res, err := archive.Export(ctx, s.st, s.cfg.Archive.ExportDir, s.cfg.Archive.Groups)
			if err != nil {
				s.log.Printf("archive schedule: %v", err)
				continue
			}
			_ = archive.PruneOldExports(s.cfg.Archive.ExportDir, s.cfg.Archive.RetainGens)
			s.log.Printf("archive schedule wrote %d groups (%d articles) to %s", res.Groups, res.Articles, res.Dir)
		}
	}
}

func (s *Server) runInpathsSchedule(ctx context.Context) {
	if s.inpaths == nil {
		return
	}
	sched := strings.ToLower(strings.TrimSpace(s.cfg.Inpaths.Schedule))
	if sched == "" {
		return
	}
	var every time.Duration
	switch sched {
	case "daily":
		every = 24 * time.Hour
	case "weekly":
		every = 7 * 24 * time.Hour
	default:
		return
	}
	s.log.Printf("inpaths schedule %s (every %s)", sched, every)
	t := time.NewTicker(every)
	defer t.Stop()
	run := func() {
		if s.inpaths.PendingArticles() > 0 {
			if path, err := s.inpaths.Flush(); err != nil {
				s.log.Printf("inpaths flush: %v", err)
			} else {
				s.log.Printf("inpaths flushed %s", path)
			}
		}
		settings, err := mail.ForInpaths(ctx, s.st, s.cfg)
		if err != nil {
			s.log.Printf("inpaths mail: %v", err)
			return
		}
		if strings.TrimSpace(settings.Host) == "" {
			return
		}
		st, err := inpaths.LoadDumps(s.cfg.InpathsDir(), 32*24*time.Hour)
		if err != nil || st.Articles() == 0 {
			return
		}
		body, err := st.Report(s.cfg.Server.Pathhost)
		if err != nil {
			s.log.Printf("inpaths report: %v", err)
			return
		}
		if err := inpaths.SendReport(body, s.cfg.Server.Pathhost, s.cfg.InpathsMailTo(), s.cfg.Inpaths.Report.MailCC, inpaths.MailOpts{
			Host: settings.Host, Port: settings.Port, Username: settings.Username, Password: settings.Password,
			From: settings.From, Security: settings.Security,
		}); err != nil {
			s.log.Printf("inpaths send: %v", err)
			return
		}
		s.log.Printf("inpaths report sent to %v", s.cfg.InpathsMailTo())
		_, _ = inpaths.PruneDumps(s.cfg.InpathsDir(), 7*24*time.Hour)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

func (s *Server) purgeUnwanted(ctx context.Context) error {
	res, err := s.st.PurgeUnwantedArticles(ctx)
	if err != nil {
		return fmt.Errorf("purge unwanted: %w", err)
	}
	if s.mbox != nil {
		if err := s.mbox.Scrub(res.Groups, res.CrosspostGroups, res.MessageIDs); err != nil {
			s.log.Printf("mbox purge: %v", err)
		}
	}
	if res.Articles > 0 {
		s.log.Printf("purged %d articles from blocked or ignored groups", res.Articles)
	}
	return nil
}

func (s *Server) runExpireSchedule(ctx context.Context) {
	s.log.Printf("retention expire and stats recount on the hour UTC (history_days=%d)", s.cfg.Retention.HistoryDays)
	run := func() {
		if err := s.purgeUnwanted(ctx); err != nil {
			s.log.Printf("purge unwanted: %v", err)
		}
		res, err := s.st.Expire(ctx, s.cfg.Retention.HistoryDays)
		if err != nil {
			s.log.Printf("expire: %v", err)
		} else {
			s.ops.NoteExpire(res)
			if res.OverviewRemoved > 0 || res.ArticlesRemoved > 0 || res.HistoryRemoved > 0 {
				s.log.Printf("expire: overview=%d articles=%d history=%d",
					res.OverviewRemoved, res.ArticlesRemoved, res.HistoryRemoved)
			}
		}
		start := time.Now()
		if err := s.st.RefreshContentStats(ctx, []string{s.cfg.Server.Pathhost, s.cfg.Server.Hostname}); err != nil {
			s.log.Printf("content stats: %v", err)
			return
		}
		s.log.Printf("content stats recounted in %s", time.Since(start).Round(time.Millisecond))
	}
	run()
	for {
		now := time.Now().UTC()
		next := now.Truncate(time.Hour).Add(time.Hour)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			run()
		}
	}
}

func (s *Server) Addr() net.Addr {
	s.lnMu.Lock()
	ln := s.ln
	s.lnMu.Unlock()
	if ln == nil {
		return nil
	}
	return ln.Addr()
}

// checkPathIdentity refuses to start when peers are configured but the server
// name cannot identify this site in Path (O-08): every server started from an
// example config would claim the same identity, and a peer that sees it in Path
// skips articles it never had. Without peers the name only shows up in local
// articles, so the server starts and logs one warning.
func (s *Server) checkPathIdentity(ctx context.Context) error {
	problems := s.cfg.PathIdentityProblems()
	if len(problems) == 0 {
		return nil
	}
	msgs := make([]string, len(problems))
	for i, p := range problems {
		msgs[i] = p.String()
	}
	detail := strings.Join(msgs, "; ")
	enabled, err := s.st.ListEnabledPeers(ctx)
	if err != nil {
		return fmt.Errorf("list peers: %w", err)
	}
	// YAML peers count only while the peers table is empty: SeedPeers copies them then.
	yamlPeers := 0
	if n, err := s.st.CountPeers(ctx); err != nil {
		return fmt.Errorf("count peers: %w", err)
	} else if n == 0 {
		yamlPeers = len(s.cfg.Peers)
	}
	if len(enabled) == 0 && yamlPeers == 0 {
		s.log.Printf("warning: %s; fine without peers, but set it to this server's FQDN before adding any", detail)
		return nil
	}
	return fmt.Errorf("refusing to start: %s.\n"+
		"  Peers are configured (%d enabled in the database, %d to seed from peers: in the config), and\n"+
		"  this name would go into every article fed to them. Set it to this server's fully qualified\n"+
		"  domain name (config file, env variable, or serve --hostname), or disable the peers",
		detail, len(enabled), yamlPeers)
}

// SeedPeers copies YAML peers into an empty peers table.
func SeedPeers(ctx context.Context, st store.Store, cfg config.Config) error {
	n, err := st.CountPeers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	for _, p := range cfg.Peers {
		peer := store.Peer{Host: p.Host, Port: p.Port, Enabled: true, Notes: "seeded from YAML"}
		peerauth.PreparePeer(cfg.Server.Pathhost, &peer)
		if _, err := st.CreatePeer(ctx, peer); err != nil {
			return err
		}
	}
	return nil
}

// BootstrapAdmin creates the first admin from OPENUSENET_BOOTSTRAP_ADMIN=user:pass once.
func BootstrapAdmin(ctx context.Context, st store.Store, lg *log.Logger) error {
	n, err := st.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	raw := strings.TrimSpace(os.Getenv("OPENUSENET_BOOTSTRAP_ADMIN"))
	if raw == "" {
		return nil
	}
	user, pass, ok := strings.Cut(raw, ":")
	if !ok || user == "" || pass == "" {
		return fmt.Errorf("OPENUSENET_BOOTSTRAP_ADMIN must be user:pass")
	}
	hash, err := auth.HashPassword(pass)
	if err != nil {
		return err
	}
	if _, err := st.CreateUser(ctx, store.User{
		Username: user, PasswordHash: hash, Role: store.RoleAdmin, CanPost: true,
		MustChangePassword: true,
	}); err != nil {
		return err
	}
	lg.Printf("bootstrap admin %q created from OPENUSENET_BOOTSTRAP_ADMIN", user)
	return nil
}

// Healthcheck dials NNTP and expects a 200/201 greeting plus CAPABILITIES.
func Healthcheck(addr string, timeout time.Duration) error {
	d := net.Dialer{Timeout: timeout}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(timeout))
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		return err
	}
	line := string(buf[:n])
	if len(line) < 3 || (line[:3] != "200" && line[:3] != "201") {
		return fmt.Errorf("unexpected greeting: %q", line)
	}
	if _, err := c.Write([]byte("CAPABILITIES\r\nQUIT\r\n")); err != nil {
		return err
	}
	return nil
}
