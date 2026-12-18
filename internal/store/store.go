package store

import (
	"context"
	"errors"
	"time"

	"openusenet/internal/mail"
	"openusenet/internal/objstore"
)

type Group struct {
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Status        string    `json:"status"` // y, n, m
	Low           int64     `json:"low"`
	High          int64     `json:"high"`
	Count         int64     `json:"count"`
	CreatedAt     time.Time `json:"created_at"`
	RetentionDays *int      `json:"retention_days,omitempty"` // nil = inherit forever default
	RetentionMode string    `json:"retention_mode,omitempty"` // auto | whitelist | blocked
	Origin        string    `json:"origin,omitempty"`         // isc | control | local | admin
}

const (
	OriginISC     = "isc"
	OriginControl = "control"
	OriginLocal   = "local"
	OriginAdmin   = "admin"
)

const (
	RetentionModeAuto      = "auto"
	RetentionModeWhitelist = "whitelist"
	RetentionModeBlocked   = "blocked"
)

// PurgeResult is what was removed because a group is ignored or blocked.
// Groups are the ignored or blocked names. CrosspostGroups are other groups
// that also carried a removed article. MessageIDs stay in history.
type PurgeResult struct {
	Articles        int
	Groups          []string
	CrosspostGroups []string
	MessageIDs      []string
}

// GroupAlert is an admin review item (e.g. binary flood).
type GroupAlert struct {
	ID        int64     `json:"id"`
	GroupName string    `json:"group_name"`
	Kind      string    `json:"kind"`
	Detail    string    `json:"detail"`
	Status    string    `json:"status"` // open | blocked | whitelisted | dismissed
	CreatedAt time.Time `json:"created_at"`
}

const (
	AlertKindBinaryFlood = "binary_flood"
	AlertOpen            = "open"
	AlertBlocked         = "blocked"
	AlertWhitelisted     = "whitelisted"
	AlertDismissed       = "dismissed"
)

// FloodParams controls auto short-retention when a group is binary-flooded.
type FloodParams struct {
	Window      time.Duration
	MinBinary   int
	MinRatio    float64
	FloodDays   int
	SeedWildmat string
}

// ExpireResult summarizes a retention pass.
type ExpireResult struct {
	OverviewRemoved int `json:"overview_removed"`
	ArticlesRemoved int `json:"articles_removed"`
	HistoryRemoved  int `json:"history_removed"`
}

// FeedQueueItem is a pending outbound IHAVE offer.
type FeedQueueItem struct {
	ID          int64     `json:"id"`
	PeerID      int64     `json:"peer_id"`
	MessageID   string    `json:"message_id"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"next_attempt"`
	LastError   string    `json:"last_error"`
	CreatedAt   time.Time `json:"created_at"`
}

// FeedQueueStats summarizes outbound backlog.
type FeedQueueStats struct {
	Depth     int           `json:"depth"`
	ByPeer    map[int64]int `json:"by_peer,omitempty"`
	OldestAge time.Duration `json:"oldest_age_ns"`
}

var (
	ErrQuotaExceeded = errors.New("binary post quota exceeded")
)

type OverviewRow struct {
	Num     int64  `json:"num"`
	Subject string `json:"subject"`
	From    string `json:"from"`
	Date    string `json:"date"`
	MsgID   string `json:"message_id"`
	Refs    string `json:"references"`
	Bytes   int    `json:"bytes"`
	Lines   int    `json:"lines"`
	Xref    string `json:"xref"`
	Header  string `json:"header,omitempty"` // for HDR: the requested header value
}

type StoredArticle struct {
	Num       int64 // 0 if retrieved by msgid without a selected group
	MessageID string
	Headers   string
	Body      string
	Bytes     int
	Lines     int
	StoredAt  time.Time
	Xref      string
	Subject   string
	From      string
	Date      string
	Refs      string
}

type PostResult struct {
	MessageID string
	Xref      string
	Numbers   map[string]int64 // group -> article number
}

// ModeratorRule is a local submission address. Pattern is one wildmat.
// Address may contain a single %s, replaced with the group name using hyphens for dots.
type ModeratorRule struct {
	Pattern string `json:"pattern"`
	Address string `json:"address"`
}

// GroupRestore describes one newsgroup entry applied during a config backup restore.
type GroupRestore struct {
	Name          string
	Description   string
	Status        string
	RetentionDays *int
	RetentionMode string
	Origin        string // isc | control | local | admin | ""
}

// ConfigRestore holds validated config backup sections to apply in a single
// atomic operation. Nil pointer fields leave that section untouched.
type ConfigRestore struct {
	Peers         *[]Peer
	GroupBans     *[]string
	Moderators    *[]ModeratorRule
	Mail          *mail.Settings
	ObjectStorage *objstore.Settings
	Groups        *[]GroupRestore
}

type Store interface {
	EnsureGroup(ctx context.Context, name, desc, status string) error
	EnsureGroups(ctx context.Context, groups []Group) error
	// ApplyControlGroup creates/updates a group from a hierarchy control message (origin=control).
	// Always wins over ISC-derived data.
	ApplyControlGroup(ctx context.Context, name, desc, status string) error
	// DisableControlGroup marks a group status=n via rmgroup/checkgroups (origin=control).
	DisableControlGroup(ctx context.Context, name string) error
	CountGroups(ctx context.Context) (int, error)
	ListGroups(ctx context.Context, wildmat string) ([]Group, error)
	GetGroup(ctx context.Context, name string) (*Group, error)
	ArticleNumbers(ctx context.Context, group string, lo, hi int64) ([]int64, error)
	GetByNumber(ctx context.Context, group string, num int64) (*StoredArticle, error)
	GetByMsgID(ctx context.Context, msgid string) (*StoredArticle, error)
	Overview(ctx context.Context, group string, lo, hi int64) ([]OverviewRow, error)
	Header(ctx context.Context, group string, lo, hi int64, header string) ([]OverviewRow, error)
	NewNews(ctx context.Context, wildmat string, since time.Time) ([]string, error)
	NewGroups(ctx context.Context, since time.Time) ([]Group, error)
	HasMessageID(ctx context.Context, msgid string) (bool, error)
	RememberMessageID(ctx context.Context, msgid string) error
	CancelMessageID(ctx context.Context, msgid string) (bool, error)
	DeleteGroup(ctx context.Context, name string) error
	CountArticles(ctx context.Context) (int, error)
	RecentArticles(ctx context.Context, limit int) ([]StoredArticle, error)
	SearchGroups(ctx context.Context, query string, busyOnly bool, limit int) ([]Group, error)
	SearchArticles(ctx context.Context, query, group string, limit, offset int) ([]ArticleSearchHit, error)
	Post(ctx context.Context, headers, body, msgid, subject, from, date, refs, xref string, bytes, lines int, groups []string, isBinary bool) (*PostResult, error)
	RecordContentStats(ctx context.Context, ev ContentStatsEvent) error
	// RefreshContentStats replaces the stats snapshot with counts of articles
	// still stored. The server runs this at the top of each UTC hour.
	RefreshContentStats(ctx context.Context, excludeSites []string) error
	ContentStats(ctx context.Context) (ContentStats, error)
	Next(ctx context.Context, group string, cur int64) (*StoredArticle, error)
	Prev(ctx context.Context, group string, cur int64) (*StoredArticle, error)

	CountUsers(ctx context.Context) (int, error)
	ListUsers(ctx context.Context) ([]User, error)
	GetUser(ctx context.Context, username string) (*User, error)
	GetUserByID(ctx context.Context, id int64) (*User, error)
	CreateUser(ctx context.Context, u User) (*User, error)
	UpdateUser(ctx context.Context, username string, role string, canPost, disabled *bool, passwordHash string) error
	UpdateProfile(ctx context.Context, username, displayName, email string) error
	ChangePassword(ctx context.Context, username, passwordHash string) (*User, error)
	DeleteUser(ctx context.Context, username string) error
	GetOrCreateSecret(ctx context.Context, name string) (string, error)
	// GetMailSettings reports saved=false when the admin portal has not stored a row.
	GetMailSettings(ctx context.Context) (mail.Settings, bool, error)
	SaveMailSettings(ctx context.Context, s mail.Settings) error
	// GetObjectStorageSettings reports saved=false when object storage has not been saved in the DB.
	GetObjectStorageSettings(ctx context.Context) (objstore.Settings, bool, error)
	SaveObjectStorageSettings(ctx context.Context, s objstore.Settings) error
	// RestoreConfig applies all non-nil sections atomically.
	RestoreConfig(ctx context.Context, cfg ConfigRestore) error
	ListGroupBans(ctx context.Context) ([]string, error)
	AddGroupBan(ctx context.Context, pattern string) error
	DeleteGroupBan(ctx context.Context, pattern string) error
	// PurgeUnwantedArticles deletes every stored article filed in an ignored
	// or blocked group, including crossposted copies, so the body is not kept.
	PurgeUnwantedArticles(ctx context.Context) (PurgeResult, error)
	// ListModeratorRules returns local submission overrides in first-match order.
	// The public default is not stored here.
	ListModeratorRules(ctx context.Context) ([]ModeratorRule, error)
	AddModeratorRule(ctx context.Context, pattern, address string) error
	DeleteModeratorRule(ctx context.Context, pattern string) error

	ListPeers(ctx context.Context) ([]Peer, error)
	ListEnabledPeers(ctx context.Context) ([]Peer, error)
	GetPeer(ctx context.Context, id int64) (*Peer, error)
	CreatePeer(ctx context.Context, p Peer) (*Peer, error)
	UpdatePeer(ctx context.Context, peer Peer) (*Peer, error)
	DeletePeer(ctx context.Context, id int64) error
	CountPeers(ctx context.Context) (int, error)

	EnqueueFeed(ctx context.Context, peerID int64, msgid string) error
	ClaimFeedDue(ctx context.Context, limit int) ([]FeedQueueItem, error)
	CompleteFeed(ctx context.Context, id int64) error
	FailFeed(ctx context.Context, id int64, errMsg string, retryAfter time.Duration) error
	FlushFeedQueue(ctx context.Context, peerID int64) (int, error)
	FeedQueueStats(ctx context.Context) (FeedQueueStats, error)

	ArticlesForGroup(ctx context.Context, group string) ([]StoredArticle, error)

	ListSubscriptions(ctx context.Context, userID int64) ([]Subscription, error)
	Subscribe(ctx context.Context, userID int64, group string) error
	Unsubscribe(ctx context.Context, userID int64, group string) error
	GetReadState(ctx context.Context, userID int64, group string) (int64, error)
	SetReadState(ctx context.Context, userID int64, group string, lastReadNum int64) error

	// Retention / binary flood / user quota
	NoteAccept(ctx context.Context, groups []string, binary bool, flood FloodParams) ([]string, error)
	ConsumeBinaryPostQuota(ctx context.Context, userID int64, limit int) (used int, err error)
	BinaryPostQuotaUsed(ctx context.Context, userID int64) (int, error)
	ListGroupAlerts(ctx context.Context, status string) ([]GroupAlert, error)
	ResolveGroupAlert(ctx context.Context, id int64, action string) error
	SetGroupRetention(ctx context.Context, name string, days *int, mode string) error
	Expire(ctx context.Context, historyDays int) (ExpireResult, error)
	StorageStats(ctx context.Context) (StorageStats, error)

	Close() error
}
