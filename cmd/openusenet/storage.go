package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"time"

	"openusenet/internal/config"
	"openusenet/internal/objstore"
	"openusenet/internal/store"
)

func attachObjectStorage(ctx context.Context, st *store.Postgres, cfg config.ObjectStorage, ensureBucket bool) error {
	var s objstore.Settings
	if saved, ok, err := st.GetObjectStorageSettings(ctx); err != nil {
		return err
	} else if ok {
		s = saved.Normalize()
	} else if cfg.Enabled() {
		s = objstore.Settings{
			Endpoint:       cfg.Endpoint,
			Region:         cfg.Region,
			Bucket:         cfg.Bucket,
			Prefix:         cfg.Prefix,
			AccessKey:      cfg.AccessKey,
			SecretKey:      cfg.SecretKey,
			PathStyle:      cfg.UsePathStyle(),
			CreateBucket:   cfg.ShouldCreateBucket(),
			IndexBodyBytes: cfg.IndexBodyBytes,
		}.Normalize()
	}
	if !s.Configured() {
		return nil
	}
	cli, err := s.Client()
	if err != nil {
		return err
	}
	if ensureBucket {
		if err := cli.EnsureBucket(ctx); err != nil {
			return err
		}
	}
	st.SetObjectStore(store.ObjectOptions{
		Blobs:          cli,
		Prefix:         s.Prefix,
		IndexBodyBytes: s.IndexBodyBytes,
		Log:            log.Default(),
	})
	log.Printf("object storage enabled: endpoint=%s bucket=%s prefix=%q index_body_bytes=%d",
		cli.Endpoint(), cli.Bucket(), cli.Prefix(), s.IndexBodyBytes)
	return nil
}

func cmdStorage(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(storageHelp)
		return nil
	}
	switch args[0] {
	case "status":
		return cmdStorageStatus(args[1:])
	case "offload":
		return cmdStorageOffload(args[1:])
	default:
		return fmt.Errorf("unknown storage subcommand %q\n  openusenet storage --help", args[0])
	}
}

const storageHelp = `Usage:
  openusenet storage <command> [options]

Commands:
  status    Show how many articles are stored in PostgreSQL vs object storage
  offload   Move existing PostgreSQL article payloads into configured object storage
`

func cmdStorageStatus(args []string) error {
	fs := newFlagSet("storage status")
	cfgPath := fs.String("config", "", "Path to config.yml")
	pg := fs.String("postgres", "", "PostgreSQL URL")
	if err := parseHelp(fs, args, storageHelp); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *pg != "" {
		cfg.Storage.Postgres = *pg
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.OpenPostgres(ctx, cfg.Storage.Postgres)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if err := attachObjectStorage(ctx, st, cfg.Storage.Object, false); err != nil {
		return err
	}
	stats, err := st.StorageStats(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("mode: %s\npostgres_articles: %d (%d bytes)\nobject_articles: %d (%d bytes)\n",
		stats.Mode, stats.PostgresArticles, stats.PostgresBytes, stats.ObjectArticles, stats.ObjectBytes)
	return nil
}

func cmdStorageOffload(args []string) error {
	fs := newFlagSet("storage offload")
	cfgPath := fs.String("config", "", "Path to config.yml")
	pg := fs.String("postgres", "", "PostgreSQL URL")
	batchStr := fs.String("batch", "500", "Articles per batch")
	if err := parseHelp(fs, args, storageHelp); err != nil {
		return err
	}
	batch, err := strconv.Atoi(*batchStr)
	if err != nil || batch <= 0 {
		batch = 500
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *pg != "" {
		cfg.Storage.Postgres = *pg
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	st, err := store.OpenPostgres(ctx, cfg.Storage.Postgres)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if err := attachObjectStorage(ctx, st, cfg.Storage.Object, true); err != nil {
		return err
	}
	if stats, err := st.StorageStats(ctx); err != nil {
		return err
	} else if stats.Mode != "object" {
		return fmt.Errorf("object storage is not configured (configure under Admin → Object storage or set OPENUSENET_S3_ENDPOINT and OPENUSENET_S3_BUCKET)")
	}
	var totalMoved int
	var totalBytes int64
	for {
		res, err := st.OffloadToObjectStorage(ctx, batch)
		if err != nil {
			return err
		}
		if res.Moved == 0 {
			break
		}
		totalMoved += res.Moved
		totalBytes += res.Bytes
		log.Printf("offloaded %d articles (%d bytes total)", totalMoved, totalBytes)
	}
	fmt.Printf("offloaded %d articles (%d bytes). Run 'VACUUM FULL articles;' in PostgreSQL to reclaim local disk space.\n", totalMoved, totalBytes)
	return nil
}
