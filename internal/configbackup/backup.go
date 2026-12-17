// Package configbackup exports and restores server configuration as a gzip
// tarball of JSON files.
//
// Compatibility: format 1 is append-only. A later version must accept every
// older format it knows, apply the JSON files that are present, and leave
// any section that is absent untouched. New fields inside a JSON file must
// be optional. User accounts are never part of a backup. A backup whose
// format is newer than this build is refused so it cannot be applied halfway.
package configbackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"openusenet/internal/mail"
	"openusenet/internal/moderate"
	"openusenet/internal/store"
)

const (
	// FormatVersion is the newest backup layout this build can write and read.
	FormatVersion = 1
	product       = "openusenet"
	maxArchive    = 32 << 20
	maxFile       = 16 << 20
)

// Manifest is the first file in the tarball. Sections lists the JSON files
// this backup actually contains. A missing section is not a deletion.
type Manifest struct {
	Format    int       `json:"format"`
	Product   string    `json:"product"`
	CreatedAt time.Time `json:"created_at"`
	Sections  []string  `json:"sections"`
	Omits     []string  `json:"omits"`
}

// Result reports which sections a restore applied.
type Result struct {
	Format  int            `json:"format"`
	Applied []string       `json:"applied"`
	Skipped []string       `json:"skipped,omitempty"`
	Ignored []string       `json:"ignored,omitempty"`
	Counts  map[string]int `json:"counts,omitempty"`
}

const (
	sectionPeers      = "peers"
	sectionBans       = "group_bans"
	sectionModerators = "moderator_rules"
	sectionMail       = "mail"
	sectionGroups     = "groups"
)

var sectionFiles = []struct {
	name string
	file string
}{
	{sectionPeers, "peers.json"},
	{sectionBans, "group_bans.json"},
	{sectionModerators, "moderator_rules.json"},
	{sectionMail, "mail.json"},
	{sectionGroups, "groups.json"},
}

// Files that must never be applied, even if a tarball contains them.
var neverApply = map[string]string{
	"users.json":          "users",
	"subscriptions.json":  "subscriptions",
	"read_state.json":     "read_state",
	"articles.json":       "articles",
	"history.json":        "history",
	"feed_queue.json":     "feed_queue",
	"server_secrets.json": "server_secrets",
}

// Export writes a gzip tarball of the current configuration.
// User accounts, articles, and secrets used only for sessions are omitted.
func Export(ctx context.Context, st store.Store) ([]byte, error) {
	if st == nil {
		return nil, fmt.Errorf("no store")
	}
	files := map[string][]byte{}
	var sections []string

	peers, err := st.ListPeers(ctx)
	if err != nil {
		return nil, err
	}
	peerDocs := make([]peerDoc, 0, len(peers))
	for _, p := range peers {
		peerDocs = append(peerDocs, peerFromStore(p))
	}
	if files["peers.json"], err = marshal(peerDocs); err != nil {
		return nil, err
	}
	sections = append(sections, sectionPeers)

	bans, err := st.ListGroupBans(ctx)
	if err != nil {
		return nil, err
	}
	if bans == nil {
		bans = []string{}
	}
	if files["group_bans.json"], err = marshal(banDoc{Patterns: bans}); err != nil {
		return nil, err
	}
	sections = append(sections, sectionBans)

	rules, err := st.ListModeratorRules(ctx)
	if err != nil {
		return nil, err
	}
	if rules == nil {
		rules = []store.ModeratorRule{}
	}
	if files["moderator_rules.json"], err = marshal(rules); err != nil {
		return nil, err
	}
	sections = append(sections, sectionModerators)

	saved, ok, err := st.GetMailSettings(ctx)
	if err != nil {
		return nil, err
	}
	if ok {
		if files["mail.json"], err = marshal(mailFromSettings(saved)); err != nil {
			return nil, err
		}
		sections = append(sections, sectionMail)
	}

	groups, err := st.ListGroups(ctx, "")
	if err != nil {
		return nil, err
	}
	var groupDocs []groupDoc
	for _, g := range groups {
		if !exportGroup(g) {
			continue
		}
		groupDocs = append(groupDocs, groupFromStore(g))
	}
	if groupDocs == nil {
		groupDocs = []groupDoc{}
	}
	if files["groups.json"], err = marshal(groupDocs); err != nil {
		return nil, err
	}
	sections = append(sections, sectionGroups)

	manifest := Manifest{
		Format:    FormatVersion,
		Product:   product,
		CreatedAt: time.Now().UTC().Truncate(time.Second),
		Sections:  sections,
		Omits:     []string{"users", "articles", "subscriptions", "read_state", "server_secrets"},
	}
	if files["manifest.json"], err = marshal(manifest); err != nil {
		return nil, err
	}
	return writeTar(files)
}

// Restore replaces the sections present in r and leaves every other section
// as it is. User files inside the tarball are ignored.
func Restore(ctx context.Context, st store.Store, r io.Reader) (Result, error) {
	if st == nil {
		return Result{}, fmt.Errorf("no store")
	}
	files, err := readTar(r)
	if err != nil {
		return Result{}, err
	}
	raw, ok := files["manifest.json"]
	if !ok {
		return Result{}, fmt.Errorf("not an OpenUsenet config backup (manifest.json missing)")
	}
	var manifest Manifest
	if err := decode(raw, &manifest); err != nil {
		return Result{}, fmt.Errorf("manifest: %w", err)
	}
	if manifest.Product != "" && manifest.Product != product {
		return Result{}, fmt.Errorf("backup is for %q, not OpenUsenet", manifest.Product)
	}
	if manifest.Format < 1 || manifest.Format > FormatVersion {
		return Result{}, fmt.Errorf("backup format %d is not supported (this server reads format 1 through %d)", manifest.Format, FormatVersion)
	}
	present := map[string]bool{}
	for _, sec := range manifest.Sections {
		present[sec] = true
	}
	for _, s := range sectionFiles {
		if present[s.name] {
			if _, ok := files[s.file]; !ok {
				return Result{}, fmt.Errorf("incomplete backup: %s listed but %s is missing", s.name, s.file)
			}
		}
	}

	res := Result{Format: manifest.Format, Counts: map[string]int{}}
	for name, why := range neverApply {
		if _, ok := files[name]; ok {
			res.Ignored = append(res.Ignored, why)
		}
	}

	var peers []store.Peer
	var bans []string
	var rules []store.ModeratorRule
	var mailSettings *mail.Settings
	var groups []groupDoc
	if raw, ok := files["peers.json"]; ok {
		parsed, err := parsePeers(raw)
		if err != nil {
			return Result{}, err
		}
		peers = parsed
		res.Applied = append(res.Applied, sectionPeers)
		res.Counts[sectionPeers] = len(parsed)
	}
	if raw, ok := files["group_bans.json"]; ok {
		parsed, err := parseBans(raw)
		if err != nil {
			return Result{}, err
		}
		bans = parsed
		res.Applied = append(res.Applied, sectionBans)
		res.Counts[sectionBans] = len(parsed)
	}
	if raw, ok := files["moderator_rules.json"]; ok {
		parsed, err := parseModerators(raw)
		if err != nil {
			return Result{}, err
		}
		rules = parsed
		res.Applied = append(res.Applied, sectionModerators)
		res.Counts[sectionModerators] = len(parsed)
	}
	if raw, ok := files["mail.json"]; ok {
		parsed, err := parseMail(raw)
		if err != nil {
			return Result{}, err
		}
		mailSettings = &parsed
		res.Applied = append(res.Applied, sectionMail)
		res.Counts[sectionMail] = 1
	}
	if raw, ok := files["groups.json"]; ok {
		parsed, err := parseGroups(raw)
		if err != nil {
			return Result{}, err
		}
		groups = parsed
		res.Applied = append(res.Applied, sectionGroups)
		res.Counts[sectionGroups] = len(parsed)
	}

	if _, ok := files["peers.json"]; ok {
		if err := applyPeers(ctx, st, peers); err != nil {
			return Result{}, err
		}
	}
	if _, ok := files["group_bans.json"]; ok {
		if err := applyBans(ctx, st, bans); err != nil {
			return Result{}, err
		}
	}
	if _, ok := files["moderator_rules.json"]; ok {
		if err := applyModerators(ctx, st, rules); err != nil {
			return Result{}, err
		}
	}
	if mailSettings != nil {
		if err := st.SaveMailSettings(ctx, *mailSettings); err != nil {
			return Result{}, fmt.Errorf("mail: %w", err)
		}
	}
	if _, ok := files["groups.json"]; ok {
		if err := applyGroups(ctx, st, groups); err != nil {
			return Result{}, err
		}
	}
	return res, nil
}

type peerDoc struct {
	Name             string `json:"name"`
	PathToken        string `json:"path_token"`
	IncomingHost     string `json:"incoming_host"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	Patterns         string `json:"patterns"`
	Distributions    string `json:"distributions"`
	Flags            string `json:"flags"`
	Enabled          bool   `json:"enabled"`
	IncomingPassword string `json:"incoming_password"`
	OutgoingPassword string `json:"outgoing_password"`
	Notes            string `json:"notes"`
}

func peerFromStore(p store.Peer) peerDoc {
	p = p.Normalize()
	return peerDoc{
		Name: p.Name, PathToken: p.PathToken, IncomingHost: p.IncomingHost,
		Host: p.Host, Port: p.Port, Patterns: p.Patterns, Distributions: p.Distributions,
		Flags: p.Flags, Enabled: p.Enabled, IncomingPassword: p.IncomingPassword,
		OutgoingPassword: p.OutgoingPassword, Notes: p.Notes,
	}
}

func (d peerDoc) storePeer() store.Peer {
	return store.Peer{
		Name: d.Name, PathToken: d.PathToken, IncomingHost: d.IncomingHost,
		Host: d.Host, Port: d.Port, Patterns: d.Patterns, Distributions: d.Distributions,
		Flags: d.Flags, Enabled: d.Enabled, IncomingPassword: d.IncomingPassword,
		OutgoingPassword: d.OutgoingPassword, Notes: d.Notes,
	}.Normalize()
}

type banDoc struct {
	Patterns []string `json:"patterns"`
}

type mailDoc struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	From     string `json:"from"`
	Security string `json:"security"`
}

func mailFromSettings(s mail.Settings) mailDoc {
	s = s.Normalize()
	return mailDoc{Host: s.Host, Port: s.Port, Username: s.Username, Password: s.Password, From: s.From, Security: s.Security}
}

func (d mailDoc) settings() mail.Settings {
	return mail.Settings{Host: d.Host, Port: d.Port, Username: d.Username, Password: d.Password, From: d.From, Security: d.Security}.Normalize()
}

type groupDoc struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Status        string `json:"status"`
	RetentionDays *int   `json:"retention_days"`
	RetentionMode string `json:"retention_mode"`
	Origin        string `json:"origin,omitempty"`
}

func exportGroup(g store.Group) bool {
	switch g.Origin {
	case store.OriginLocal, store.OriginAdmin:
		return true
	}
	return g.RetentionDays != nil || strings.TrimSpace(g.RetentionMode) != ""
}

func groupFromStore(g store.Group) groupDoc {
	return groupDoc{
		Name: g.Name, Description: g.Description, Status: g.Status,
		RetentionDays: g.RetentionDays, RetentionMode: g.RetentionMode, Origin: g.Origin,
	}
}

func parsePeers(raw []byte) ([]store.Peer, error) {
	var docs []peerDoc
	if err := decode(raw, &docs); err != nil {
		return nil, fmt.Errorf("peers: %w", err)
	}
	peers := make([]store.Peer, 0, len(docs))
	seen := map[string]struct{}{}
	for _, d := range docs {
		p := d.storePeer()
		if p.Host == "" {
			return nil, fmt.Errorf("peers: host is required")
		}
		key := strings.ToLower(p.Host) + ":" + fmt.Sprint(p.Port)
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("peers: duplicate %s", key)
		}
		seen[key] = struct{}{}
		peers = append(peers, p)
	}
	return peers, nil
}

func applyPeers(ctx context.Context, st store.Store, peers []store.Peer) error {
	existing, err := st.ListPeers(ctx)
	if err != nil {
		return err
	}
	for _, p := range existing {
		if err := st.DeletePeer(ctx, p.ID); err != nil {
			return err
		}
	}
	for _, p := range peers {
		if _, err := st.CreatePeer(ctx, p); err != nil {
			return fmt.Errorf("peers: %w", err)
		}
	}
	return nil
}

func parseBans(raw []byte) ([]string, error) {
	var doc banDoc
	if err := decode(raw, &doc); err != nil {
		return nil, fmt.Errorf("group bans: %w", err)
	}
	var patterns []string
	seen := map[string]struct{}{}
	for _, p := range doc.Patterns {
		p = strings.TrimSpace(p)
		if p == "" || strings.ContainsAny(p, " \t\r\n") {
			return nil, fmt.Errorf("group bans: invalid pattern %q", p)
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		patterns = append(patterns, p)
	}
	return patterns, nil
}

func applyBans(ctx context.Context, st store.Store, patterns []string) error {
	existing, err := st.ListGroupBans(ctx)
	if err != nil {
		return err
	}
	for _, p := range existing {
		if err := st.DeleteGroupBan(ctx, p); err != nil {
			return err
		}
	}
	for _, p := range patterns {
		if err := st.AddGroupBan(ctx, p); err != nil {
			return fmt.Errorf("group bans: %w", err)
		}
	}
	return nil
}

func parseModerators(raw []byte) ([]store.ModeratorRule, error) {
	var docs []store.ModeratorRule
	if err := decode(raw, &docs); err != nil {
		return nil, fmt.Errorf("moderator rules: %w", err)
	}
	rules := make([]store.ModeratorRule, 0, len(docs))
	seen := map[string]struct{}{}
	for _, d := range docs {
		pattern, address, err := moderate.NormalizeRule(d.Pattern, d.Address)
		if err != nil {
			return nil, fmt.Errorf("moderator rules: %w", err)
		}
		if _, ok := seen[pattern]; ok {
			return nil, fmt.Errorf("moderator rules: duplicate %s", pattern)
		}
		seen[pattern] = struct{}{}
		rules = append(rules, store.ModeratorRule{Pattern: pattern, Address: address})
	}
	return rules, nil
}

func applyModerators(ctx context.Context, st store.Store, rules []store.ModeratorRule) error {
	existing, err := st.ListModeratorRules(ctx)
	if err != nil {
		return err
	}
	for _, r := range existing {
		if err := st.DeleteModeratorRule(ctx, r.Pattern); err != nil {
			return err
		}
	}
	for _, r := range rules {
		if err := st.AddModeratorRule(ctx, r.Pattern, r.Address); err != nil {
			return fmt.Errorf("moderator rules: %w", err)
		}
	}
	return nil
}

func parseMail(raw []byte) (mail.Settings, error) {
	var doc mailDoc
	if err := decode(raw, &doc); err != nil {
		return mail.Settings{}, fmt.Errorf("mail: %w", err)
	}
	s := doc.settings()
	if err := s.Validate(); err != nil {
		return mail.Settings{}, fmt.Errorf("mail: %w", err)
	}
	return s, nil
}

func parseGroups(raw []byte) ([]groupDoc, error) {
	var docs []groupDoc
	if err := decode(raw, &docs); err != nil {
		return nil, fmt.Errorf("groups: %w", err)
	}
	seen := map[string]struct{}{}
	for i, d := range docs {
		name := strings.TrimSpace(d.Name)
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			return nil, fmt.Errorf("groups: invalid name %q", d.Name)
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("groups: duplicate %s", name)
		}
		seen[key] = struct{}{}
		status := strings.TrimSpace(d.Status)
		if status == "" {
			status = "y"
		}
		switch status {
		case "y", "n", "m":
		default:
			return nil, fmt.Errorf("groups: %s has status %q", name, status)
		}
		mode := strings.TrimSpace(d.RetentionMode)
		switch mode {
		case "", store.RetentionModeAuto, store.RetentionModeWhitelist, store.RetentionModeBlocked:
		default:
			return nil, fmt.Errorf("groups: %s has retention mode %q", name, mode)
		}
		if d.RetentionDays != nil && *d.RetentionDays < 0 {
			return nil, fmt.Errorf("groups: %s has a negative retention", name)
		}
		docs[i].Name = name
		docs[i].Status = status
		docs[i].RetentionMode = mode
	}
	return docs, nil
}

func applyGroups(ctx context.Context, st store.Store, docs []groupDoc) error {
	for _, d := range docs {
		if err := st.EnsureGroup(ctx, d.Name, d.Description, d.Status); err != nil {
			return fmt.Errorf("groups: %w", err)
		}
		if err := st.SetGroupRetention(ctx, d.Name, d.RetentionDays, d.RetentionMode); err != nil {
			return fmt.Errorf("groups: %w", err)
		}
	}
	return nil
}

func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decode keeps unknown fields. A newer backup can add optional keys, and an
// older backup simply omits keys this version does not write.
func decode(raw []byte, dest any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return dec.Decode(dest)
}

func writeTar(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	order := []string{"manifest.json"}
	for _, s := range sectionFiles {
		if _, ok := files[s.file]; ok {
			order = append(order, s.file)
		}
	}
	now := time.Now().UTC()
	for _, name := range order {
		body := files[name]
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(body)),
			ModTime: now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func readTar(r io.Reader) (map[string][]byte, error) {
	gz, err := gzip.NewReader(io.LimitReader(r, maxArchive+1))
	if err != nil {
		return nil, fmt.Errorf("backup must be a gzip tarball")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string][]byte{}
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read backup: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != '\x00' {
			continue
		}
		name := path.Clean("/" + hdr.Name)
		name = strings.TrimPrefix(name, "/")
		if name == "" || strings.Contains(name, "/") || path.Base(name) != name {
			return nil, fmt.Errorf("backup contains an unexpected path %q", hdr.Name)
		}
		if hdr.Size < 0 || hdr.Size > maxFile {
			return nil, fmt.Errorf("%s is too large", name)
		}
		body, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return nil, err
		}
		if int64(len(body)) > hdr.Size {
			return nil, fmt.Errorf("%s is too large", name)
		}
		total += int64(len(body))
		if total > maxArchive {
			return nil, fmt.Errorf("backup is too large")
		}
		files[name] = body
	}
	return files, nil
}
