package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"openusenet/internal/config"
	"openusenet/internal/nntp"
	"openusenet/internal/objstore"
	"openusenet/internal/reader"
	"openusenet/internal/store"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("openusenet-reader: ")
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return cmdServe(nil)
	}
	switch args[0] {
	case "-h", "--help":
		fmt.Print(rootHelp)
		return nil
	case "serve":
		return cmdServe(args[1:])
	case "healthcheck":
		return cmdHealth(args[1:])
	case "version":
		fmt.Printf("OpenUsenetReader %s\n", nntp.Version)
		return nil
	default:
		return fmt.Errorf("unknown command %q\n  openusenet-reader --help", args[0])
	}
}

const rootHelp = `OpenUsenetReader — standalone or paired web newsreader.

Usage:
  openusenet-reader <command> [options]

Commands:
  serve         Run the web newsreader HTTP server (default)
  healthcheck   Check /healthz on the running reader (for container HEALTHCHECK)
  version       Print version

Modes:
  Paired mode (with OpenUsenetServer):
    Set POSTGRES_HOST (or OPENUSENET_POSTGRES) and OPENUSENET_URL (e.g. http://127.0.0.1:8080).
  Standalone mode (any NNTP server, no OpenUsenetServer required):
    Set NNTP_HOST (or configure the NNTP server in the web UI under Settings).
    Optional: NNTP_PORT, NNTP_TLS (auto|plain|starttls|tls), NNTP_USER, NNTP_PASSWORD,
              READER_DATA_DIR (default /var/lib/openusenet-reader), READER_AUTH (user:pass).
`

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	httpAddr := fs.String("http", envOr("READER_HTTP", ":8081"), "HTTP listen address")
	dataDir := fs.String("data-dir", envOr("READER_DATA_DIR", "/var/lib/openusenet-reader"), "Standalone state directory")
	serverURL := fs.String("server-url", envOr("OPENUSENET_URL", ""), "OpenUsenetServer HTTP URL (paired mode)")
	pgURL := fs.String("postgres", "", "PostgreSQL URL (paired mode)")
	hostname := fs.String("hostname", envOr("OPENUSENET_HOSTNAME", ""), "Display hostname (paired mode)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pg := strings.TrimSpace(*pgURL)
	if pg == "" {
		pg = config.PostgresURLFromEnv()
	}
	if pg == "" {
		pg = strings.TrimSpace(os.Getenv("OPENUSENET_POSTGRES"))
	}

	var svc *reader.Service
	if pg != "" {
		st, err := store.OpenPostgres(ctx, pg)
		if err != nil {
			return fmt.Errorf("paired mode postgres: %w", err)
		}
		defer func() { _ = st.Close() }()
		var fallback objstore.Settings
		if objCfg := config.ObjectStorageFromEnv(); objCfg.Enabled() {
			fallback = objstore.Settings{
				Endpoint:       objCfg.Endpoint,
				Region:         objCfg.Region,
				Bucket:         objCfg.Bucket,
				Prefix:         objCfg.Prefix,
				AccessKey:      objCfg.AccessKey,
				SecretKey:      objCfg.SecretKey,
				PathStyle:      objCfg.UsePathStyle(),
				CreateBucket:   false,
				IndexBodyBytes: objCfg.IndexBodyBytes,
			}.Normalize()
		}
		if err := st.EnableObjectStoreSync(ctx, fallback, log.Default()); err != nil {
			return fmt.Errorf("paired mode object storage: %w", err)
		}
		sURL := strings.TrimSpace(*serverURL)
		if sURL == "" {
			sURL = "http://127.0.0.1:8080"
		}
		svc = reader.NewPaired(st, sURL, *hostname, log.Default())
		log.Printf("running in paired mode (server=%s)", sURL)
	} else {
		port, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("NNTP_PORT")))
		defaults := reader.ServerConfig{
			Host:     os.Getenv("NNTP_HOST"),
			Port:     port,
			TLS:      os.Getenv("NNTP_TLS"),
			Username: os.Getenv("NNTP_USER"),
			Password: os.Getenv("NNTP_PASSWORD"),
		}
		state, err := reader.OpenStandaloneState(*dataDir, defaults)
		if err != nil {
			return fmt.Errorf("standalone state (%s): %w", *dataDir, err)
		}
		var authUser, authPass string
		if raw := strings.TrimSpace(os.Getenv("READER_AUTH")); raw != "" {
			u, p, ok := strings.Cut(raw, ":")
			if !ok || u == "" || p == "" {
				return fmt.Errorf("READER_AUTH must be user:pass")
			}
			authUser, authPass = u, p
		}
		svc = reader.NewStandalone(state, authUser, authPass, log.Default())
		if srv := state.Server(); srv.Host != "" {
			log.Printf("running in standalone mode (nntp=%s tls=%s)", srv.Addr(), srv.TLS)
		} else {
			log.Printf("running in standalone mode (configure NNTP server in Settings)")
		}
	}

	addr := config.NormalizeListen(*httpAddr)
	hs := &http.Server{Addr: addr, Handler: svc.Handler()}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = hs.Shutdown(c)
	}()
	log.Printf("listening on %s", addr)
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func cmdHealth(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8081", "Reader HTTP host:port")
	timeout := fs.Duration("timeout", 3*time.Second, "Timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cli := &http.Client{Timeout: *timeout}
	resp, err := cli.Get("http://" + strings.TrimPrefix(*addr, "http://") + "/healthz")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck status %d", resp.StatusCode)
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
