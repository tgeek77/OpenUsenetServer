package configbackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"openusenet/internal/mail"
	"openusenet/internal/objstore"
	"openusenet/internal/store"
)

func TestRoundTripOmitsUsers(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if _, err := st.CreateUser(ctx, store.User{Username: "alice", PasswordHash: "hash", Role: store.RoleUser}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePeer(ctx, store.Peer{
		Name: "news.example", Host: "news.example", IncomingHost: "in.example",
		Port: 119, Patterns: "*", Enabled: true, IncomingPassword: "in", OutgoingPassword: "out",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddGroupBan(ctx, "alt.binaries.*"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddModeratorRule(ctx, "local.*", "desk@example.org"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMailSettings(ctx, mail.Settings{Host: "127.0.0.1", Port: 25, From: "news@example.org", Security: "plain", Password: "smtp-secret"}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureGroup(ctx, "local.test", "Local", "y"); err != nil {
		t.Fatal(err)
	}
	days := 7
	if err := st.SetGroupRetention(ctx, "local.test", &days, store.RetentionModeAuto); err != nil {
		t.Fatal(err)
	}

	raw, err := Export(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	files := untar(t, raw)
	joined := append(append([]byte{}, files["peers.json"]...), files["mail.json"]...)
	if bytes.Contains(joined, []byte("alice")) || bytes.Contains(joined, []byte("\"hash\"")) {
		t.Fatal("backup contains a user account")
	}
	if !bytes.Contains(files["mail.json"], []byte("smtp-secret")) || !bytes.Contains(files["peers.json"], []byte("\"in\"")) {
		t.Fatal("backup dropped peering or mail credentials")
	}

	other := store.NewMemory()
	if _, err := other.CreateUser(ctx, store.User{Username: "bob", PasswordHash: "keep", Role: store.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.CreatePeer(ctx, store.Peer{Host: "gone.example", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := other.AddGroupBan(ctx, "junk.*"); err != nil {
		t.Fatal(err)
	}
	res, err := Restore(ctx, other, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if res.Format != FormatVersion {
		t.Fatalf("format %d", res.Format)
	}
	users, err := other.ListUsers(ctx)
	if err != nil || len(users) != 1 || users[0].Username != "bob" {
		t.Fatalf("users changed: %+v %v", users, err)
	}
	peers, err := other.ListPeers(ctx)
	if err != nil || len(peers) != 1 || peers[0].Host != "news.example" || peers[0].IncomingPassword != "in" || peers[0].OutgoingPassword != "out" {
		t.Fatalf("peers: %+v %v", peers, err)
	}
	bans, err := other.ListGroupBans(ctx)
	if err != nil || len(bans) != 1 || bans[0] != "alt.binaries.*" {
		t.Fatalf("bans: %v %v", bans, err)
	}
	rules, err := other.ListModeratorRules(ctx)
	if err != nil || len(rules) != 1 || rules[0].Address != "desk@example.org" {
		t.Fatalf("rules: %+v %v", rules, err)
	}
	saved, ok, err := other.GetMailSettings(ctx)
	if err != nil || !ok || saved.Password != "smtp-secret" || saved.From != "news@example.org" {
		t.Fatalf("mail: %+v ok=%v %v", saved, ok, err)
	}
	g, err := other.GetGroup(ctx, "local.test")
	if err != nil || g == nil || g.RetentionDays == nil || *g.RetentionDays != 7 {
		t.Fatalf("group: %+v %v", g, err)
	}
}

func TestOlderBackupLeavesNewSections(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if err := st.AddGroupBan(ctx, "keep.*"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, store.User{Username: "carol", PasswordHash: "h"}); err != nil {
		t.Fatal(err)
	}
	raw := mustTar(t, map[string]any{
		"manifest.json": Manifest{Format: 1, Product: "openusenet", CreatedAt: time.Now().UTC(), Sections: []string{"peers"}, Omits: []string{"users"}},
		"peers.json": []map[string]any{{
			"name": "old", "host": "old.example", "port": 119, "enabled": true,
			"patterns": "*", "extra_future_field": true,
		}},
		"users.json":  []map[string]string{{"username": "mallory", "password_hash": "nope"}},
		"future.json": map[string]string{"widget": "1"},
	})
	res, err := Restore(ctx, st, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 1 || res.Applied[0] != "peers" {
		t.Fatalf("applied %v", res.Applied)
	}
	if len(res.Ignored) != 1 || res.Ignored[0] != "users" {
		t.Fatalf("ignored %v", res.Ignored)
	}
	bans, _ := st.ListGroupBans(ctx)
	if len(bans) != 1 || bans[0] != "keep.*" {
		t.Fatalf("bans wiped: %v", bans)
	}
	users, _ := st.ListUsers(ctx)
	if len(users) != 1 || users[0].Username != "carol" {
		t.Fatalf("users: %+v", users)
	}
	peers, _ := st.ListPeers(ctx)
	if len(peers) != 1 || peers[0].Host != "old.example" || !peers[0].Enabled {
		t.Fatalf("peers: %+v", peers)
	}
}

func TestRejectsNewerFormat(t *testing.T) {
	raw := mustTar(t, map[string]any{
		"manifest.json": Manifest{Format: 99, Product: "openusenet", Sections: []string{}},
	})
	_, err := Restore(context.Background(), store.NewMemory(), bytes.NewReader(raw))
	if err == nil || !strings.Contains(err.Error(), "format 99") {
		t.Fatalf("err %v", err)
	}
}

func mustTar(t *testing.T, files map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, v := range files {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), ModTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func untar(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[hdr.Name] = body
	}
	return files
}

func TestObjectStorageRoundTripAndBackwardsCompat(t *testing.T) {
	ctx := context.Background()
	src := store.NewMemory()
	want := objstore.Settings{
		Endpoint:       "https://s3.us-east-1.amazonaws.com",
		Region:         "us-east-1",
		Bucket:         "ous-articles",
		Prefix:         "prod",
		AccessKey:      "AKIAEXAMPLE",
		SecretKey:      "super-secret-key",
		PathStyle:      false,
		CreateBucket:   true,
		IndexBodyBytes: 4096,
	}
	if err := src.SaveObjectStorageSettings(ctx, want); err != nil {
		t.Fatal(err)
	}

	raw, err := Export(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	files := untar(t, raw)
	if _, ok := files["object_storage.json"]; !ok {
		t.Fatal("object_storage.json missing from export")
	}

	dst := store.NewMemory()
	res, err := Restore(ctx, dst, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts["object_storage"] != 1 {
		t.Fatalf("expected object_storage count=1, got %+v", res.Counts)
	}
	got, ok, err := dst.GetObjectStorageSettings(ctx)
	if err != nil || !ok {
		t.Fatalf("GetObjectStorageSettings: ok=%v err=%v", ok, err)
	}
	if got != want {
		t.Fatalf("restored object storage mismatch:\ngot  %+v\nwant %+v", got, want)
	}

	// Older backup without object_storage.json leaves existing settings untouched.
	legacy := store.NewMemory()
	legacyRaw, err := Export(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, bytes.NewReader(legacyRaw)); err != nil {
		t.Fatal(err)
	}
	still, ok, err := dst.GetObjectStorageSettings(ctx)
	if err != nil || !ok || still != want {
		t.Fatalf("older backup clobbered object storage: ok=%v %+v %v", ok, still, err)
	}
}

func TestRestorePreservesISCGroupOrigin(t *testing.T) {
	ctx := context.Background()
	src := store.NewMemory()
	// Seed an ISC group and tune its retention so Export includes it.
	if err := src.EnsureGroups(ctx, []store.Group{{Name: "comp.lang.go", Description: "Old desc", Status: "y"}}); err != nil {
		t.Fatal(err)
	}
	days := 14
	if err := src.SetGroupRetention(ctx, "comp.lang.go", &days, store.RetentionModeAuto); err != nil {
		t.Fatal(err)
	}

	raw, err := Export(ctx, src)
	if err != nil {
		t.Fatal(err)
	}

	// Restore onto a server that already has comp.lang.go from ISC sync.
	dst := store.NewMemory()
	if err := dst.EnsureGroups(ctx, []store.Group{{Name: "comp.lang.go", Description: "Old desc", Status: "y"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	g, err := dst.GetGroup(ctx, "comp.lang.go")
	if err != nil || g == nil {
		t.Fatalf("GetGroup: %v %v", g, err)
	}
	if g.Origin != store.OriginISC {
		t.Fatalf("expected origin=%q, got %q", store.OriginISC, g.Origin)
	}
	if g.RetentionDays == nil || *g.RetentionDays != 14 {
		t.Fatalf("expected retention=14, got %+v", g.RetentionDays)
	}
	// Subsequent ISC sync must still be able to update the group.
	if err := dst.EnsureGroups(ctx, []store.Group{{Name: "comp.lang.go", Description: "Updated by ISC", Status: "m"}}); err != nil {
		t.Fatal(err)
	}
	g, _ = dst.GetGroup(ctx, "comp.lang.go")
	if g.Description != "Updated by ISC" || g.Status != "m" {
		t.Fatalf("ISC sync failed to update restored ISC group: %+v", g)
	}

	// Restore onto a fresh server (before ISC sync) also keeps origin=isc.
	fresh := store.NewMemory()
	if _, err := Restore(ctx, fresh, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	gf, _ := fresh.GetGroup(ctx, "comp.lang.go")
	if gf == nil || gf.Origin != store.OriginISC {
		t.Fatalf("fresh restore expected origin=isc, got %+v", gf)
	}
}

func TestRestoreConfigIsAtomicOnError(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if _, err := st.CreatePeer(ctx, store.Peer{Name: "keep", Host: "keep.example", Port: 119}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddGroupBan(ctx, "alt.binaries.*"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddModeratorRule(ctx, "local.*", "mod@example.org"); err != nil {
		t.Fatal(err)
	}

	// Invalid group status inside RestoreConfig must leave peers, bans, and moderators intact.
	emptyPeers := []store.Peer{}
	emptyBans := []string{}
	emptyMods := []store.ModeratorRule{}
	badGroups := []store.GroupRestore{{Name: "local.bad", Status: "z"}}
	err := st.RestoreConfig(ctx, store.ConfigRestore{
		Peers:      &emptyPeers,
		GroupBans:  &emptyBans,
		Moderators: &emptyMods,
		Groups:     &badGroups,
	})
	if err == nil {
		t.Fatal("expected error for invalid group status")
	}
	peers, _ := st.ListPeers(ctx)
	bans, _ := st.ListGroupBans(ctx)
	mods, _ := st.ListModeratorRules(ctx)
	if len(peers) != 1 || peers[0].Host != "keep.example" {
		t.Fatalf("peers clobbered on failed restore: %+v", peers)
	}
	if len(bans) != 1 || bans[0] != "alt.binaries.*" {
		t.Fatalf("bans clobbered on failed restore: %+v", bans)
	}
	if len(mods) != 1 || mods[0].Pattern != "local.*" {
		t.Fatalf("moderator rules clobbered on failed restore: %+v", mods)
	}
}
