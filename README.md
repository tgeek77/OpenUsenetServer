# OpenUsenetServer

**Version 0.9.0**

A modern easy-to-setup NNTP server based on [INN](https://www.eyrie.org/~eagle/software/inn/).

Thanks to Russ Allbery, Julien Élie, and all of the developers of INN!

## Why use OpenUsenetServer?

OpenUsenetServer (OUS) is for people who want to run a real Usenet peer without spending a weekend in the weeds.

- **Compose-first** — `docker compose up` brings up NNTP, PostgreSQL, Cleanfeed, and the web server.
- **One binary, clear config** — hostname, peers, and retention live in YAML or environment variables.
- **Web admin** — newsreader, stats, ops, peer management, usenet full-text search, and INN-compatible peering snippets in the browser.
- **Ready to peer** — Uses INN newsfeeds-style patterns and flags.
- **Spam-aware by default** — cleanfeed-ng ships in the image and can reject junk on ingest.
- **Archives** — Backup newsgroups on-demand, scheduled, and import historical Usenet from the Internet Archive to your newsgroups.
- **Built for hobbyists** — a single VM hobbyist peer is a first-class deployment, not an afterthought.

OUS speaks the same protocols and peering habits the network already uses, so you can join existing peers and grow from there.

## Changelog

Since 0.6.0.

### 0.9.0

- Config backup and atomic restore (`/api/config-backup`): export and restore peers, ignored groups, moderator rules, saved mail settings, saved object storage settings, and local/retention-tuned groups while preserving ISC/control origins, user accounts, and articles.
- Separate web newsreader container (`jsevans/openusenet-reader`): run paired with OpenUsenetServer, omit the newsreader on server-only installs (`OPENUSENET_READER=false`), or run standalone against any NNTP/NNTPS server (`docker-compose.reader.yml`).
- Optional S3-compatible object storage for article headers and bodies (AWS S3, Cloudflare R2, Backblaze B2, Wasabi, self-hosted S3, etc.), configurable in Admin → Object storage or via `OPENUSENET_S3_*` / `config.yml`, with `openusenet storage status` and `openusenet storage offload`.

### 0.8.0

- Portal themes: OpenUsenet, Yaru, Adwaita, and Breeze, each with a dark variant.
- Ignore binary groups by wildcard. Matching articles are deleted and refused, including crossposts, and the live mbox spool is scrubbed. Hall of shame lists those groups.
- Stats are rebuilt from articles still stored, at the top of each UTC hour.
- Reader: unsubscribe, and an 80-column compose ruler that hard-wraps lines.
- XOVER sends `Xref: host group:number`, so Newsreaders can fetch the article it just listed.
- The web newsreader decodes RFC 2047 Subject and From text. NNTP articles stay encoded.

### 0.7.0

- Admin SMTP settings for a local relay or ports 25, 465, and 587, including implicit TLS on 465.
- Unapproved posts to moderated groups are mailed to the moderator and not stored. Moderator addresses are configurable. TOP1000 reports use the same mail server.
- Local Injection-Date is an RFC 5322 date, so INN peers accept it.
- Reader list contrast, and the compose form ignores a second click while a post is sending.

## Screenshots

Web portal at a glance (Reader and Stats for every logged-in user; Ops and Admin for admins).

**Reader** — subscriptions, threaded overview, and article view:

![OpenUsenet Reader showing news.admin.peering](pictures/ous-reader.png)

**Stats** — populated groups, top non-binary groups (today / all-time), posters, and Path providers:

![OpenUsenet Stats dashboard with top groups and pie chart](pictures/ous-stats.png)

**Ops** — pause / throttle / go, health and feed queues, expire and cancel:

![OpenUsenet Ops dashboard with server mode and peer health](pictures/ous-ops.png)

**Admin** — peers, binary-flood alerts, and users:

![OpenUsenet Admin with peers, flood alerts, and user list](pictures/ous-admin.png)

**Archive** — export/import `.mbox.gz` and recent jobs (on the Admin page):

![OpenUsenet archive export and import jobs](pictures/ous-archive.png)

## Quick start (Docker Compose)

Pull the published image from Docker Hub — no local Go toolchain required:

```bash
cp .env.example .env
# set OPENUSENET_HOSTNAME, ADMIN_DOMAIN, ACME_EMAIL for a public host
# optional first admin: OPENUSENET_BOOTSTRAP_ADMIN=admin:changeme
docker compose pull
docker compose up -d
printf 'CAPABILITIES\r\nQUIT\r\n' | timeout 3 nc 127.0.0.1 119
# admin (local):  http://127.0.0.1:8080/
# admin (public): https://$ADMIN_DOMAIN/   # Caddy + Let's Encrypt; see docs/tls.md
```

`OPENUSENET_HOSTNAME` (or `server.hostname` in `config.yml`) is this server's Path identity and Message-ID domain; peers use it for loop detection, so it must be the server's own FQDN. The shipped value `news.example.org` is a placeholder: with it (or `localhost`, `*.local`, `*.invalid`, other example names, or an IP address) `openusenet serve` refuses to start while any peer is configured, and only logs a warning when there are none. The admin portal then refuses to create or enable peers, and the feeder sends nothing, until the name is fixed. `OPENUSENET_PATHHOST` / `server.pathhost` sets a different Path identity (empty means the same as the hostname; `docker-compose.yml` passes it through).

Compose uses `jsevans/openusenet:0.9.0` and `jsevans/openusenet-reader:0.9.0` by default (`OPENUSENET_IMAGE` / `OPENUSENET_READER_IMAGE` override the tags).

### Running server and newsreader separately

The web newsreader runs in its own container (`reader`, image `jsevans/openusenet-reader`) so you can install both together or either one on its own:

- **Together (default):** `docker compose up -d` starts `postgres`, `openusenet`, `reader`, and `caddy`. The Reader tab works inside the portal just like before.
- **OpenUsenetServer without the newsreader:** start only the server stack (`docker compose up -d postgres openusenet caddy`) or set `OPENUSENET_READER=false` in `.env`. The portal automatically hides the Reader tab while keeping Stats, Ops, and Admin.
- **Standalone web newsreader only (any NNTP/NNTPS server, no OpenUsenetServer or PostgreSQL):**
  ```bash
  docker compose -f docker-compose.reader.yml up -d
  # open http://127.0.0.1:8081/ and configure your NNTP server under Settings
  ```

### Optional S3-compatible object storage

PostgreSQL still holds config, users, peers, history, and overview metadata, while article headers and bodies can be offloaded to any S3-compatible bucket (AWS S3, Cloudflare R2, Backblaze B2, Wasabi, self-hosted S3, etc.). Configure it in **Admin → Object storage** (stored in PostgreSQL and included in **Config backup**), or via `OPENUSENET_S3_ENDPOINT`, `OPENUSENET_S3_BUCKET`, `OPENUSENET_S3_ACCESS_KEY`, and `OPENUSENET_S3_SECRET_KEY` in `.env` (or `storage.object` in `config.yml`).

Existing PostgreSQL-stored articles remain readable seamlessly, and can be moved into the bucket on demand with `openusenet storage offload` (check counts with `openusenet storage status`).

Default seed group: `local.test`, plus the ISC `active` / `newsgroups` files from https://ftp.isc.org/usenet/CONFIG/ (pulled on `openusenet migrate`).

Caddy terminates HTTPS for the admin portal on ports 80/443. Port 8080 is bound to localhost only. NNTPS (563) is not enabled in Compose yet; cleartext NNTP on 119 is what peers use today.

### Build the image yourself

Only needed if you are developing OUS or want an unreleased tree:

```bash
docker build -t jsevans/openusenet:0.9.0 -t jsevans/openusenet:latest .
# or: docker compose build
docker compose up -d
```

To build the Go binary directly on Debian (where `golang-go` defaults to `GOTOOLCHAIN=local` with an older Go), enable automatic toolchain download:

```bash
GOTOOLCHAIN=auto go build ./cmd/openusenet
```

## Auth

- Anonymous NNTP **read** is allowed.
- Once any user exists, **POST** requires `AUTHINFO USER` / `AUTHINFO PASS` with `can_post` or `admin`.
- Admin portal requires login. First admin: setup page, `openusenet user add --admin ...`, or `OPENUSENET_BOOTSTRAP_ADMIN=user:pass`.

## Layout

| Path | Role |
|------|------|
| `cmd/openusenet` | Server CLI |
| `cmd/openusenet-reader` | Separate web newsreader CLI (paired or standalone NNTP) |
| `internal/nntp` | RFC 3977 session |
| `internal/store` | PostgreSQL (and in-memory tests) |
| `internal/admin` | Admin portal |
| `internal/reader` | Separate web newsreader service and NNTP client |
| `pictures/` | Portal screenshots for this README |
| `internal/archive` | Live mbox spool + mbox.gz export/import |
| `docs/backup-and-archive.md` | Backup / IA notes |
| `docs/tls.md` | Caddy / Let's Encrypt admin HTTPS; NNTPS later |
| `config.example.yml` | Local config |
| `docker/Caddyfile` | Reverse proxy for admin HTTPS |

License: BSD 2-Clause.
