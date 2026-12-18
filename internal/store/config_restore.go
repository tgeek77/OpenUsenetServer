package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"openusenet/internal/mail"
	"openusenet/internal/moderate"
	"openusenet/internal/objstore"
)

func normalizeRestoreOrigin(origin string) string {
	switch strings.TrimSpace(origin) {
	case OriginISC, OriginControl, OriginLocal, OriginAdmin:
		return strings.TrimSpace(origin)
	default:
		return OriginLocal
	}
}

func validateConfigRestore(cfg ConfigRestore) (
	peers []Peer, hasPeers bool,
	bans []string, hasBans bool,
	mods []ModeratorRule, hasMods bool,
	mailSet mail.Settings, hasMail bool,
	objSet objstore.Settings, hasObj bool,
	groups []GroupRestore, hasGroups bool,
	err error,
) {
	if cfg.Peers != nil {
		hasPeers = true
		peers = make([]Peer, 0, len(*cfg.Peers))
		seen := map[string]struct{}{}
		for _, p := range *cfg.Peers {
			p = p.Normalize()
			if p.Host == "" {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, errors.New("peers: host required")
			}
			key := strings.ToLower(p.Host) + ":" + fmt.Sprint(p.Port)
			if _, ok := seen[key]; ok {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("peers: duplicate %s", key)
			}
			seen[key] = struct{}{}
			peers = append(peers, p)
		}
	}
	if cfg.GroupBans != nil {
		hasBans = true
		bans = make([]string, 0, len(*cfg.GroupBans))
		seen := map[string]struct{}{}
		for _, p := range *cfg.GroupBans {
			p = strings.TrimSpace(p)
			if p == "" || strings.ContainsAny(p, " \t\r\n") {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("group bans: invalid pattern %q", p)
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			bans = append(bans, p)
		}
	}
	if cfg.Moderators != nil {
		hasMods = true
		mods = make([]ModeratorRule, 0, len(*cfg.Moderators))
		seen := map[string]struct{}{}
		for _, r := range *cfg.Moderators {
			pat, addr, merr := moderate.NormalizeRule(r.Pattern, r.Address)
			if merr != nil {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("moderator rules: %w", merr)
			}
			if _, ok := seen[pat]; ok {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("moderator rules: duplicate %s", pat)
			}
			seen[pat] = struct{}{}
			mods = append(mods, ModeratorRule{Pattern: pat, Address: addr})
		}
	}
	if cfg.Mail != nil {
		hasMail = true
		mailSet = cfg.Mail.Normalize()
		if verr := mailSet.Validate(); verr != nil {
			return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("mail: %w", verr)
		}
	}
	if cfg.ObjectStorage != nil {
		hasObj = true
		objSet = cfg.ObjectStorage.Normalize()
		if verr := objSet.Validate(); verr != nil {
			return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("object_storage: %w", verr)
		}
	}
	if cfg.Groups != nil {
		hasGroups = true
		groups = make([]GroupRestore, 0, len(*cfg.Groups))
		seen := map[string]struct{}{}
		for _, g := range *cfg.Groups {
			name := strings.TrimSpace(g.Name)
			if name == "" || strings.ContainsAny(name, " \t\r\n") {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("groups: invalid name %q", g.Name)
			}
			key := strings.ToLower(name)
			if _, ok := seen[key]; ok {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("groups: duplicate %s", name)
			}
			seen[key] = struct{}{}
			status := strings.TrimSpace(g.Status)
			if status == "" {
				status = "y"
			}
			switch status {
			case "y", "n", "m":
			default:
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("groups: %s has status %q", name, status)
			}
			mode := strings.TrimSpace(g.RetentionMode)
			switch mode {
			case "", RetentionModeAuto, RetentionModeWhitelist, RetentionModeBlocked:
			default:
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("groups: %s has retention mode %q", name, mode)
			}
			if g.RetentionDays != nil && *g.RetentionDays < 0 {
				return nil, false, nil, false, nil, false, mail.Settings{}, false, objstore.Settings{}, false, nil, false, fmt.Errorf("groups: %s has a negative retention", name)
			}
			var days *int
			if g.RetentionDays != nil {
				v := *g.RetentionDays
				days = &v
			}
			groups = append(groups, GroupRestore{
				Name:          name,
				Description:   g.Description,
				Status:        status,
				RetentionDays: days,
				RetentionMode: mode,
				Origin:        normalizeRestoreOrigin(g.Origin),
			})
		}
	}
	return
}

// RestoreConfig applies every non-nil config backup section in a single
// PostgreSQL transaction, preserving ISC/control group origins.
func (p *Postgres) RestoreConfig(ctx context.Context, cfg ConfigRestore) error {
	peers, hasPeers, bans, hasBans, mods, hasMods, mailSet, hasMail, objSet, hasObj, groups, hasGroups, err := validateConfigRestore(cfg)
	if err != nil {
		return err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if hasPeers {
		if _, err := tx.Exec(ctx, `DELETE FROM peers`); err != nil {
			return fmt.Errorf("peers: %w", err)
		}
		for _, peer := range peers {
			if _, err := tx.Exec(ctx, `
				INSERT INTO peers (name, path_token, incoming_host, host, port, patterns, distributions, flags,
					enabled, incoming_password, outgoing_password, notes)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
				peer.Name, peer.PathToken, peer.IncomingHost, peer.Host, peer.Port,
				peer.Patterns, peer.Distributions, peer.Flags, peer.Enabled,
				peer.IncomingPassword, peer.OutgoingPassword, peer.Notes); err != nil {
				return fmt.Errorf("peers: %w", err)
			}
		}
	}
	if hasBans {
		if _, err := tx.Exec(ctx, `DELETE FROM group_bans`); err != nil {
			return fmt.Errorf("group bans: %w", err)
		}
		for _, pat := range bans {
			if _, err := tx.Exec(ctx, `INSERT INTO group_bans (pattern) VALUES ($1) ON CONFLICT DO NOTHING`, pat); err != nil {
				return fmt.Errorf("group bans: %w", err)
			}
		}
	}
	if hasMods {
		if _, err := tx.Exec(ctx, `DELETE FROM moderator_rules`); err != nil {
			return fmt.Errorf("moderator rules: %w", err)
		}
		for _, r := range mods {
			if _, err := tx.Exec(ctx, `
				INSERT INTO moderator_rules (pattern, address) VALUES ($1, $2)
				ON CONFLICT (pattern) DO UPDATE SET address = EXCLUDED.address`, r.Pattern, r.Address); err != nil {
				return fmt.Errorf("moderator rules: %w", err)
			}
		}
	}
	if hasMail {
		if _, err := tx.Exec(ctx, `
			INSERT INTO mail_settings (id, host, port, username, password, from_addr, security, updated_at)
			VALUES (1, $1, $2, $3, $4, $5, $6, now())
			ON CONFLICT (id) DO UPDATE SET
				host = EXCLUDED.host,
				port = EXCLUDED.port,
				username = EXCLUDED.username,
				password = EXCLUDED.password,
				from_addr = EXCLUDED.from_addr,
				security = EXCLUDED.security,
				updated_at = now()`,
			mailSet.Host, mailSet.Port, mailSet.Username, mailSet.Password, mailSet.From, mailSet.Security); err != nil {
			return fmt.Errorf("mail: %w", err)
		}
	}
	if hasObj {
		if _, err := tx.Exec(ctx, `
			INSERT INTO object_storage_settings
				(id, endpoint, region, bucket, prefix, access_key, secret_key, path_style, create_bucket, index_body_bytes, updated_at)
			VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $9, now())
			ON CONFLICT (id) DO UPDATE SET
				endpoint = EXCLUDED.endpoint,
				region = EXCLUDED.region,
				bucket = EXCLUDED.bucket,
				prefix = EXCLUDED.prefix,
				access_key = EXCLUDED.access_key,
				secret_key = EXCLUDED.secret_key,
				path_style = EXCLUDED.path_style,
				create_bucket = EXCLUDED.create_bucket,
				index_body_bytes = EXCLUDED.index_body_bytes,
				updated_at = now()`,
			objSet.Endpoint, objSet.Region, objSet.Bucket, objSet.Prefix, objSet.AccessKey, objSet.SecretKey,
			objSet.PathStyle, objSet.CreateBucket, objSet.IndexBodyBytes); err != nil {
			return fmt.Errorf("object_storage: %w", err)
		}
	}
	if hasGroups {
		for _, g := range groups {
			if _, err := tx.Exec(ctx, `
				INSERT INTO newsgroups (name, description, status, origin, retention_days, retention_mode)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (name) DO UPDATE SET
					description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE newsgroups.description END,
					status = EXCLUDED.status,
					origin = CASE
						WHEN newsgroups.origin = 'control' THEN 'control'
						WHEN EXCLUDED.origin = 'isc' THEN newsgroups.origin
						ELSE EXCLUDED.origin
					END,
					retention_days = EXCLUDED.retention_days,
					retention_mode = EXCLUDED.retention_mode`,
				g.Name, g.Description, g.Status, g.Origin, g.RetentionDays, g.RetentionMode); err != nil {
				return fmt.Errorf("groups: %w", err)
			}
		}
	}
	return tx.Commit(ctx)
}

// RestoreConfig validates all non-nil sections up front and applies them
// atomically under m.mu, preserving ISC/control group origins.
func (m *Memory) RestoreConfig(_ context.Context, cfg ConfigRestore) error {
	peers, hasPeers, bans, hasBans, mods, hasMods, mailSet, hasMail, objSet, hasObj, groups, hasGroups, err := validateConfigRestore(cfg)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if hasPeers {
		newPeers := make(map[int64]*Peer, len(peers))
		now := time.Now()
		for _, p := range peers {
			m.nextPID++
			cp := p
			cp.ID = m.nextPID
			cp.Created = now
			newPeers[cp.ID] = &cp
		}
		m.peers = newPeers
		m.feedQ = nil
	}
	if hasBans {
		m.bans = append([]string(nil), bans...)
	}
	if hasMods {
		m.modRules = append([]ModeratorRule(nil), mods...)
	}
	if hasMail {
		m.mailSet = mailSet
		m.mailSaved = true
	}
	if hasObj {
		m.objSet = objSet
		m.objSaved = true
	}
	if hasGroups {
		now := time.Now()
		for _, g := range groups {
			var days *int
			if g.RetentionDays != nil {
				v := *g.RetentionDays
				days = &v
			}
			if cur, ok := m.groups[g.Name]; ok {
				if g.Description != "" {
					cur.Description = g.Description
				}
				cur.Status = g.Status
				switch {
				case cur.Origin == OriginControl:
					// keep control origin
				case g.Origin == OriginISC:
					if cur.Origin == "" {
						cur.Origin = OriginISC
					}
				default:
					cur.Origin = g.Origin
				}
				cur.RetentionDays = days
				cur.RetentionMode = g.RetentionMode
			} else {
				m.groups[g.Name] = &memGroup{Group: Group{
					Name:          g.Name,
					Description:   g.Description,
					Status:        g.Status,
					Origin:        g.Origin,
					RetentionDays: days,
					RetentionMode: g.RetentionMode,
					CreatedAt:     now,
				}}
				m.byNum[g.Name] = map[int64]*memArt{}
			}
		}
	}
	return nil
}
