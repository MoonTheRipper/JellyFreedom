package store

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// sxxeyy extracts season/episode numbers from a string like "Show S01E08".
var sxxeyy = regexp.MustCompile(`(?i)s(\d{1,2})[\s._-]*e(\d{1,3})`)

// ── Identity ──────────────────────────────────────────────────────────────────
//
// A row's identity used to be a bare TMDB integer. It is now a PAIR: which catalogue
// issued the id, and the id as that catalogue spells it. The reason is concrete — the
// next metadata provider's stable identifier is a UUID like
// "cc5a1adf-5ba4-441f-bcf0-6ade6fcd1e6c". Stored in the INTEGER tmdb_id column SQLite
// would coerce it to 0 without complaint, and every row from that provider would
// collapse onto the single identity (0, media_type, season, episode) — one show
// silently overwriting the next.
//
// The change is strictly ADDITIVE, and that is not a stylistic preference. There are
// live .strm files in the user's Jellyfin libraries containing URLs of the form
// /play/tv/1622/14/1?t=<hmac>, and the HMAC signs the identity string "tv:1622:14:1"
// (cmd/orchestrator/playtoken.go). Renaming tmdb_id, retyping it, or changing what it
// means for an existing row would invalidate every one of those tokens at once and
// break playback of the whole library. So tmdb_id keeps its name, its INTEGER type and
// its meaning; provider/provider_id sit BESIDE it and are the key the store matches on.
//
// For a TMDB row the two are redundant by construction: provider is "tmdb" and
// provider_id is the decimal spelling of tmdb_id. Redundancy that a caller can get
// wrong is a bug waiting to happen, so it is not left to discipline — every write path
// runs the pair through reconcileIdentity, which fills in whichever half the caller
// omitted and REFUSES a row whose two halves contradict each other.

// ProviderTMDB is the identity namespace of every row that existed before the provider
// dimension did, and the default the new columns carry. Its provider_id is always the
// decimal spelling of the row's tmdb_id.
const ProviderTMDB = "tmdb"

// Identity is the provider-qualified key of one library or queue row: which catalogue,
// which id in that catalogue, and — for TV — which episode of it. Season and Episode
// are 0 for a movie, and 0 is a REAL value there, not a "not set" sentinel.
type Identity struct {
	Provider   string
	ProviderID string
	MediaType  string // "movie" | "tv"
	Season     int
	Episode    int
}

// TMDBIdentity builds the identity of a TMDB row from the integer id the rest of the
// system still speaks in. It is the single place the int→string spelling happens, so
// the conversion cannot drift between call sites.
func TMDBIdentity(tmdbID int, mediaType string, season, episode int) Identity {
	return Identity{
		Provider:   ProviderTMDB,
		ProviderID: strconv.Itoa(tmdbID),
		MediaType:  mediaType,
		Season:     season,
		Episode:    episode,
	}
}

// canonical fills in the provider default. A zero-valued Provider must mean "tmdb"
// rather than matching nothing at all: a lookup that silently returns no rows because
// a struct field was left blank is the failure mode this whole change exists to
// prevent, and it would be indistinguishable from a genuine miss.
func (id Identity) canonical() Identity {
	if id.Provider == "" {
		id.Provider = ProviderTMDB
	}
	return id
}

// reconcileIdentity makes the provider pair and the legacy TMDB integer agree, in
// place, or reports why they cannot. Every write path calls it, which is what turns
// "keep these three fields consistent" from a comment into an enforced invariant —
// a caller that sets one and forgets the other gets a correct row, and a caller that
// sets both to different things gets an error instead of a corrupted identity.
//
// The rules:
//
//   - No provider at all means TMDB, matching the column default and every row that
//     predates these columns.
//   - A TMDB row's two spellings must agree; whichever the caller supplied fills in
//     the other. This is what lets cmd/orchestrator keep building QueueItem{TMDBID: n}
//     literals with no knowledge that providers exist.
//   - A non-TMDB row MUST carry a provider_id — its identity is the only one it has.
//   - A non-TMDB row must NOT carry a tmdb_id. One row, one identity: a row claiming
//     both would be found by a TMDB lookup and by a provider lookup, as two different
//     things, and there would be no way to say which was right.
func reconcileIdentity(provider, providerID *string, tmdbID *int) error {
	if *provider == "" {
		*provider = ProviderTMDB
	}
	if *provider != ProviderTMDB {
		if *providerID == "" {
			return fmt.Errorf("store: provider %q row has an empty provider_id", *provider)
		}
		if *tmdbID != 0 {
			return fmt.Errorf(
				"store: row claims provider %q id %q AND tmdb_id %d — a row has exactly one identity",
				*provider, *providerID, *tmdbID)
		}
		return nil
	}
	canonical := strconv.Itoa(*tmdbID)
	switch {
	case *providerID == "":
		*providerID = canonical
	case *tmdbID == 0:
		// The caller spoke in provider terms; recover the integer so the .strm URL,
		// the play token and the web UI's tmdb_id all keep working for this row.
		n, err := strconv.Atoi(*providerID)
		if err != nil {
			return fmt.Errorf("store: tmdb provider_id %q is not an integer", *providerID)
		}
		*tmdbID = n
	case *providerID != canonical:
		return fmt.Errorf("store: tmdb_id %d and provider_id %q are different identities", *tmdbID, *providerID)
	}
	return nil
}

// identityOnRead repairs the pair coming OUT of the database. Post-migration no row
// should need it — the backfill guarantees provider_id is populated — but a row
// written by an older binary between the ALTER and the backfill would carry the ”
// default, and returning that to a caller would hand them a row with no identity.
func identityOnRead(provider, providerID *string, tmdbID int) {
	if *provider == "" {
		*provider = ProviderTMDB
	}
	if *providerID == "" && *provider == ProviderTMDB {
		*providerID = strconv.Itoa(tmdbID)
	}
}

// Item is one library entry. JSON field names are snake_case and LOCKED by the API
// contract — the web UI reads exactly these names.
type Item struct {
	ID     int64 `json:"id"`
	TMDBID int   `json:"tmdb_id"`
	// Provider and ProviderID are the row's real identity; TMDBID above is the TMDB
	// spelling of it and stays for the .strm URLs and the web UI. See the Identity
	// block at the top of this file for why both exist.
	Provider     string     `json:"provider"`
	ProviderID   string     `json:"provider_id"`
	MediaType    string     `json:"media_type"` // "movie" | "tv"
	Title        string     `json:"title"`
	Year         string     `json:"year"`
	InfoHash     string     `json:"info_hash"`
	FileIndex    int        `json:"file_index"`
	StrmPath     string     `json:"strm_path"`
	LibraryName  string     `json:"library_name"`
	Status       string     `json:"status"` // "requested" | "ready" | "stale" (expired, revivable)
	Seeders      int        `json:"seeders"`
	Updated      time.Time  `json:"updated"`
	RequestedBy  string     `json:"requested_by"`
	IsPrivate    bool       `json:"is_private"`
	PosterURL    string     `json:"poster_url"`
	Magnet       string     `json:"magnet"`        // the magnet used — kept so a dropped torrent can be re-added
	ReleaseTitle string     `json:"release_title"` // the chosen release name, e.g. "Inception.2010.1080p.BluRay.x264"
	StaleSince   *time.Time `json:"stale_since"`   // when it went stale; nil while ready
	Season       int        `json:"season"`        // 0 for movies
	Episode      int        `json:"episode"`       // 0 for movies
}

// Redacted returns a copy of the item with server-side/secret fields blanked, for
// serialisation to an UNAUTHENTICATED caller. Magnets carry tracker lists, strm_path
// is a server filesystem path, and requested_by is another user's identity — none of
// which an anonymous LAN visitor may see. (API contract §2.)
func (i Item) Redacted() Item {
	i.Magnet = ""
	i.StrmPath = ""
	i.RequestedBy = ""
	return i
}

// SetTMDBIdentity sets all three identity fields of a TMDB item together. Prefer it to
// assigning TMDBID directly: it is impossible to use and end up with a half-set
// identity, which is exactly the mistake the redundancy invites.
func (i *Item) SetTMDBIdentity(tmdbID int) {
	i.TMDBID, i.Provider, i.ProviderID = tmdbID, ProviderTMDB, strconv.Itoa(tmdbID)
}

// SetProviderIdentity sets a NON-TMDB identity, clearing TMDBID because the row does
// not have one. Setting it back to a real TMDB id afterwards would make the row claim
// two identities, and Upsert refuses such a row.
func (i *Item) SetProviderIdentity(provider, providerID string) {
	i.Provider, i.ProviderID, i.TMDBID = provider, providerID, 0
}

// Identity returns the row's provider-qualified key, filling in the TMDB default for a
// struct whose provider fields were never set.
func (i Item) Identity() Identity {
	return Identity{Provider: i.Provider, ProviderID: i.ProviderID,
		MediaType: i.MediaType, Season: i.Season, Episode: i.Episode}.canonical()
}

// itemCols is the canonical SELECT column list for Item rows. provider/provider_id are
// APPENDED rather than placed beside tmdb_id: scanItem reads positionally, and adding
// them in the middle would silently shift every field after it.
const itemCols = `id,tmdb_id,media_type,title,year,info_hash,file_index,strm_path,library_name,status,seeders,updated,requested_by,is_private,poster_url,magnet,release_title,stale_since,season,episode,provider,provider_id`

// Queue stage tokens — a CLOSED, ordered set the UI renders as a stepper.
// Progress stays free-text human prose; Stage is the machine-readable position.
// (API contract §6.)
const (
	StageQueued    = "queued"
	StageIndexing  = "indexing"
	StagePicking   = "picking"
	StageAdding    = "adding"
	StageVerifying = "verifying"
	StageWriting   = "writing"
	StageDone      = "done"
	StageFailed    = "failed"
	StageCancelled = "cancelled"
)

type QueueItem struct {
	ID     int64 `json:"id"`
	TMDBID int   `json:"tmdb_id"`
	// Provider and ProviderID are the row's real identity — see the Identity block at
	// the top of this file. The unique index that stops duplicate in-flight rows keys
	// on these, not on tmdb_id.
	Provider       string `json:"provider"`
	ProviderID     string `json:"provider_id"`
	MediaType      string `json:"media_type"`
	Title          string `json:"title"`
	Year           string `json:"year"`
	PosterURL      string `json:"poster_url"`
	Season         int    `json:"season"`
	Episode        int    `json:"episode"`
	LibraryName    string `json:"library_name"`
	RequestedBy    string `json:"requested_by"`
	MagnetOverride string `json:"magnet_override"`
	// Priority is written by Enqueue and only read by NextPending's ORDER BY; it is not
	// scanned back. 1 = one title requested by hand, 0 = bulk (season, subscription).
	Priority  int       `json:"-"`
	Status    string    `json:"status"` // pending|processing|done|failed|cancelled
	Progress  string    `json:"progress"`
	Stage     string    `json:"stage"`
	ErrorMsg  string    `json:"error_msg"`
	InfoHash  string    `json:"info_hash"`
	StrmPath  string    `json:"strm_path"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Diagnosis is a JSON blob explaining a "no release found" failure. It is served
	// only from GET /api/queue/{id}/diagnosis, never inline in the queue list.
	Diagnosis string `json:"-"`
}

// Redacted blanks the fields an unauthenticated caller must not see. (API contract §2.)
func (q QueueItem) Redacted() QueueItem {
	q.MagnetOverride = ""
	q.StrmPath = ""
	q.RequestedBy = ""
	return q
}

// SetTMDBIdentity sets all three identity fields of a TMDB queue row together.
func (q *QueueItem) SetTMDBIdentity(tmdbID int) {
	q.TMDBID, q.Provider, q.ProviderID = tmdbID, ProviderTMDB, strconv.Itoa(tmdbID)
}

// SetProviderIdentity sets a NON-TMDB identity, clearing TMDBID because the row does
// not have one. See Item.SetProviderIdentity.
func (q *QueueItem) SetProviderIdentity(provider, providerID string) {
	q.Provider, q.ProviderID, q.TMDBID = provider, providerID, 0
}

// Identity returns the row's provider-qualified key.
func (q QueueItem) Identity() Identity {
	return Identity{Provider: q.Provider, ProviderID: q.ProviderID,
		MediaType: q.MediaType, Season: q.Season, Episode: q.Episode}.canonical()
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	// PasswordHash MUST never be serialised. Tagged json:"-" so no handler can leak
	// the bcrypt hash by marshalling a User directly.
	PasswordHash   string    `json:"-"`
	JellyfinUserID string    `json:"jellyfin_user_id"`
	AuthSource     string    `json:"auth_source"` // "local" | "jellyfin"
	IsAdmin        bool      `json:"is_admin"`
	CreatedAt      time.Time `json:"created_at"`
}

// ── Library visibility ────────────────────────────────────────────────────────
//
// An admin decides which libraries each account may see. A library a user cannot see
// has to be invisible EVERYWHERE — not merely absent from one list — which is why the
// rule lives in the SQL of every viewer-scoped read rather than in the handlers. A
// predicate in a handler is a predicate the next handler forgets.
//
// THE DEFAULT IS DENY, and the choice is not a close call.
//
// The two candidates fail in opposite directions. Default-ALLOW means the moment an
// operator adds an "Adults" library to config.yaml it is visible to every account on
// the box, including the child's, until somebody remembers to go and revoke it — the
// system is wrong by default and is only made right by an action nobody is prompted to
// take. Default-DENY means a freshly created account opens onto an empty app until the
// admin grants it something — the system is useless by default and is made useful by an
// action the admin is already taking (they just created the account and are looking at
// its settings). One failure mode shows a child content the household meant to withhold;
// the other shows a new user a blank page for as long as it takes to tick a box. Only
// one of those is recoverable after the fact, so: deny.
//
// The default install is untouched by this, which is the point. It has one account, that
// account is the admin, and an admin bypasses the gate entirely — the single-user case
// never sees a grant, never needs a grant, and requires no configuration.
//
// TWO CONSEQUENCES WORTH STATING PLAINLY:
//
//  1. An ANONYMOUS caller is denied every library. Viewer's zero value carries UserID 0,
//     users.id is AUTOINCREMENT and therefore never 0, so the grant subquery matches
//     nothing and the deny falls out of the same predicate with no special case. This is
//     deliberate and it is load-bearing: if logging out revealed a library that logging
//     in hid, the child simply logs out. This project has already been bitten by exactly
//     that shape of bug once (see the Visibility block below the Items section), and
//     ListQueue, ListQueueGroups and ListSubscriptions already return nothing at all to
//     an anonymous caller. The change here is that /api/library and /api/library/status
//     now do too, for any item that belongs to a named library.
//
//  2. An EMPTY library_name is exempt. It is not a library: config.Load refuses a
//     library with an empty name (internal/config/config.go), so no configured library
//     can ever be called "", and a row carrying '' is either a legacy row written before
//     libraries existed or a request that named no destination. Such a row names nothing
//     to hide, and it stays governed by the per-item and per-owner rules that already
//     applied to it. Nor is '' a hole a user can climb through: the request handlers
//     resolve an empty library to a concrete library the caller may actually use before
//     the row is ever written, and the queue worker always stores the resolved
//     library's real name, so nothing a non-admin does can produce a '' row any more.
//
// The gate COMPOSES with the existing per-item is_private/requested_by gate rather than
// replacing it. Both predicates are ANDed: hiding a library never exposes a private
// item, and owning a private item never reveals a library you were not granted.

// Viewer is who is asking. Every read that can reveal a library's existence or its
// contents takes one, by value, instead of a pair of loose strings and bools — so a
// caller cannot reach the "show me everything" branch by forgetting an argument.
//
// The ZERO VALUE IS THE MOST RESTRICTIVE ONE: an anonymous, non-admin viewer with no
// user id and therefore no grants. That is not an accident of Go's defaults, it is the
// property being relied on. A handler that neglects to fill this in denies rather than
// discloses, and the tests below assert it.
//
// UserID is what the library gate keys on; Username is what the pre-existing ownership
// gate (requested_by) keys on. Both are needed because the two gates key on different
// things for good reasons — see the block above.
type Viewer struct {
	UserID   int64
	Username string
	IsAdmin  bool
}

// ViewerOf builds a Viewer from an authenticated user, or the anonymous Viewer from nil.
// It is the ONLY conversion, so "logged out" cannot be spelled two ways.
func ViewerOf(u *User) Viewer {
	if u == nil {
		return Viewer{}
	}
	return Viewer{UserID: u.ID, Username: u.Username, IsAdmin: u.IsAdmin}
}

// Anonymous reports whether nobody is signed in. Kept as a method so the meaning of
// "anonymous" is defined once rather than re-derived at each call site.
func (v Viewer) Anonymous() bool { return v.UserID == 0 && v.Username == "" }

// libraryScopeSQL is the predicate that restricts a query to the libraries the viewer
// may see. It takes exactly one argument, the viewer's user id.
//
// It is a correlated subquery rather than an IN(...) list built in Go on purpose. A list
// built in Go needs a second round trip and, worse, needs the caller to remember to make
// it — and a caller who forgets gets an unfiltered query rather than an empty one. As a
// literal fragment spliced into the WHERE clause, the only way to omit the filter is to
// omit it visibly.
//
// See the Library visibility block for why an empty library_name is exempt.
const libraryScopeSQL = `(library_name='' OR library_name IN (` +
	`SELECT library_name FROM user_library_access WHERE user_id=?))`

// libraryScope returns the predicate and its arguments for this viewer, or ("", nil) for
// an admin, who bypasses the gate. Callers append both to the WHERE clause they are
// already building, so the admin bypass is one branch in one place.
func (v Viewer) libraryScope() (string, []any) {
	if v.IsAdmin {
		return "", nil
	}
	return libraryScopeSQL, []any{v.UserID}
}

// LibraryAccess returns the library names granted to one user, in name order. It is the
// read side of the admin API; it says nothing about admin status, because an admin's
// access is not stored as grants — it is the absence of the gate.
func (s *Store) LibraryAccess(userID int64) ([]string, error) {
	rows, err := s.db.Query(
		`SELECT library_name FROM user_library_access WHERE user_id=? ORDER BY library_name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Never nil: the handler marshals this straight to JSON, and `null` and `[]` mean
	// different things to a UI drawing a list of checkboxes.
	names := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}

// SetLibraryAccess REPLACES a user's grants with exactly the named set.
//
// Replace rather than add/remove because the admin UI edits a whole checkbox list, and a
// PUT of the full set is the only shape that cannot lose a concurrent revocation: an
// incremental "remove X" that races a "remove Y" leaves one of them applied, while two
// full replacements leave the state one of the admins actually asked for.
//
// It runs in a transaction so a caller can never observe the DELETE without the INSERTs
// — the window between them is a window in which the user can see NOTHING, which is at
// least the safe direction, but a half-applied grant set is still not a state anybody
// asked for.
func (s *Store) SetLibraryAccess(userID int64, libraries []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful Commit
	if _, err := tx.Exec(`DELETE FROM user_library_access WHERE user_id=?`, userID); err != nil {
		return fmt.Errorf("clear library access: %w", err)
	}
	for _, name := range libraries {
		if name == "" {
			// '' is not a library (see the Library visibility block); storing it would
			// be a grant that grants nothing and reads back as a phantom entry.
			continue
		}
		// OR IGNORE rather than an error: a caller sending the same name twice means
		// the same thing as sending it once, and the primary key would otherwise turn
		// a harmless duplicate into a failed save.
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO user_library_access (user_id, library_name) VALUES (?,?)`,
			userID, name); err != nil {
			return fmt.Errorf("grant library access: %w", err)
		}
	}
	return tx.Commit()
}

// CanUseLibrary reports whether the viewer may see, request into, or act on a named
// library. It is the single-value form of the gate, for the paths that are handed one
// library name rather than filtering a set of rows.
//
// It FAILS CLOSED on a database error: an unanswerable question about permission is
// answered "no", never "probably fine". (EpisodeActive above takes the same position for
// the same reason.)
func (s *Store) CanUseLibrary(v Viewer, name string) (bool, error) {
	if v.IsAdmin {
		return true, nil
	}
	if name == "" {
		return true, nil // not a library — see the Library visibility block
	}
	var n int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM user_library_access WHERE user_id=? AND library_name=?`,
		v.UserID, name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// FilterLibraries returns the subset of names the viewer may see, in the order given.
//
// The order is the caller's, and it is meaningful: the request handlers pass the default
// library first and use the first survivor, so "the default library, unless you cannot
// see it" is expressed by the ordering rather than by a second lookup.
func (s *Store) FilterLibraries(v Viewer, names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	if v.IsAdmin {
		return append(out, names...), nil
	}
	granted, err := s.LibraryAccess(v.UserID)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(granted))
	for _, g := range granted {
		allowed[g] = true
	}
	for _, n := range names {
		if allowed[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

// Subscription auto-fetches newly-aired episodes of a TV season for airing shows.
//
// Provider and ProviderID are present on the struct so the API shape matches Item and
// QueueItem, but the subscriptions TABLE is NOT provider-partitioned yet and the fields
// are derived rather than stored — always ("tmdb", the tmdb_id). Partitioning it means
// rebuilding the UNIQUE constraint, which is a table rebuild rather than an additive
// column, so it is deliberately out of this change. Until then UpsertSubscription
// REFUSES a non-TMDB subscription outright rather than writing a row whose provider
// would be silently dropped and whose identity would collide with TMDB's.
type Subscription struct {
	ID          int64      `json:"id"`
	TMDBID      int        `json:"tmdb_id"`
	Provider    string     `json:"provider"`
	ProviderID  string     `json:"provider_id"`
	Season      int        `json:"season"`
	Title       string     `json:"title"`
	PosterURL   string     `json:"poster_url"`
	LibraryName string     `json:"library_name"`
	RequestedBy string     `json:"requested_by"`
	IsAiring    bool       `json:"is_airing"`
	LastChecked *time.Time `json:"last_checked"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Redacted blanks the fields an unauthenticated caller must not see. (API contract §2.)
func (s Subscription) Redacted() Subscription {
	s.RequestedBy = ""
	return s
}

// SetTMDBIdentity sets all three identity fields of a TMDB subscription together.
func (s *Subscription) SetTMDBIdentity(tmdbID int) {
	s.TMDBID, s.Provider, s.ProviderID = tmdbID, ProviderTMDB, strconv.Itoa(tmdbID)
}

type Store struct {
	db *sql.DB
}

// DSN builds the modernc.org/sqlite connection string for a database file.
//
// Every pragma here is load-bearing:
//
//   - busy_timeout   — without it SQLite returns SQLITE_BUSY *immediately* on any write
//     contention. With a 3s worker tick, HTTP handlers, and background
//     tasks all writing, that meant the overwhelming majority of
//     concurrent writes simply failed.
//   - journal_mode=WAL — readers no longer block the writer (and vice versa), which is the
//     actual fix for a read-heavy dashboard polling next to a writer.
//   - foreign_keys     — enforced rather than silently ignored, so referential bugs surface.
//   - _txlock=immediate — take the write lock at BEGIN instead of upgrading mid-transaction,
//     which is what turns a deadlock into a retriable busy wait.
func DSN(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "_pragma=busy_timeout(10000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(on)" +
		"&_txlock=immediate"
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// SQLite permits exactly one writer. Serialising at the pool removes write
	// contention entirely rather than relying on every caller to retry; busy_timeout
	// above still covers contention from *other processes* (e.g. a `sqlite3` shell).
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	// sql.Open is lazy — force a real connection now so a bad path/permission fails
	// at startup instead of on the first request.
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open db %s: %w", path, err)
	}

	// AFTER the ping, because sql.Open is lazy and the file does not exist until a real
	// connection is made — chmod before this point silently no-ops on ENOENT, which is
	// exactly what the first version of this did.
	//
	// SQLite creates the file 0666 &^ umask, i.e. 0644 under systemd's default 0022 —
	// world-readable. The rows include session tokens stored in PLAINTEXT (a copied token is
	// a logged-in admin), play.hmac_key, and every provider API key, so this mode is the only
	// thing between another local account and an admin session. The data directory is 0700
	// too; this is the second lock on the same door.
	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn("store: could not restrict the database file mode", "path", path, "err", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping verifies the database is actually usable. /healthz calls it so liveness means
// "the process is up AND its own storage answers", not just "the process is up".
func (s *Store) Ping() error { return s.db.Ping() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS sessions (
		token   TEXT    PRIMARY KEY,
		expires DATETIME NOT NULL
	);
	CREATE TABLE IF NOT EXISTS users (
		id               INTEGER  PRIMARY KEY AUTOINCREMENT,
		username         TEXT     NOT NULL UNIQUE,
		password_hash    TEXT     NOT NULL DEFAULT '',
		jellyfin_user_id TEXT     NOT NULL DEFAULT '',
		auth_source      TEXT     NOT NULL DEFAULT 'local',
		is_admin         INTEGER  NOT NULL DEFAULT 0,
		created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	-- user_library_access is an ALLOW-LIST: one row per library a user may see.
	-- Absence of a row is a DENIAL, not an omission. See the Library visibility
	-- block further down for why the default is deny rather than allow.
	--
	-- The key is (user_id, library_name) and NOT (username, library_name), so
	-- renaming a user through PATCH /api/users/{id} carries their grants with them
	-- instead of silently revoking every one. users.id is AUTOINCREMENT, so an id is
	-- never reused and a newly created account can never inherit a deleted account's
	-- grants; ON DELETE CASCADE removes them when the account goes (foreign_keys is
	-- ON in DSN(), so the cascade is real and not decorative).
	--
	-- library_name is a config value, not a row in a table we own, so there is
	-- deliberately no foreign key on it: a library removed from config.yaml leaves a
	-- dangling grant that grants nothing, and re-adding the library restores it. That
	-- is the behaviour an operator editing YAML expects, and a dangling grant can only
	-- ever be inert — it names something that does not exist.
	CREATE TABLE IF NOT EXISTS user_library_access (
		user_id      INTEGER NOT NULL,
		library_name TEXT    NOT NULL,
		granted_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (user_id, library_name),
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS items (
		id         INTEGER  PRIMARY KEY AUTOINCREMENT,
		tmdb_id    INTEGER  NOT NULL,
		media_type TEXT     NOT NULL,
		title      TEXT     NOT NULL,
		year       TEXT     NOT NULL,
		info_hash  TEXT     NOT NULL DEFAULT '',
		file_index INTEGER  NOT NULL DEFAULT 0,
		strm_path  TEXT     NOT NULL DEFAULT '',
		status     TEXT     NOT NULL DEFAULT 'requested',
		seeders    INTEGER  NOT NULL DEFAULT 0,
		updated    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(strm_path)
	);
	CREATE TABLE IF NOT EXISTS queue (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		tmdb_id         INTEGER NOT NULL,
		media_type      TEXT    NOT NULL,
		title           TEXT    NOT NULL DEFAULT '',
		year            TEXT    NOT NULL DEFAULT '',
		poster_url      TEXT    NOT NULL DEFAULT '',
		season          INTEGER NOT NULL DEFAULT 0,
		episode         INTEGER NOT NULL DEFAULT 0,
		library_name    TEXT    NOT NULL DEFAULT '',
		requested_by    TEXT    NOT NULL DEFAULT '',
		magnet_override TEXT    NOT NULL DEFAULT '',
		status          TEXT    NOT NULL DEFAULT 'pending',
		progress        TEXT    NOT NULL DEFAULT '',
		error_msg       TEXT    NOT NULL DEFAULT '',
		info_hash       TEXT    NOT NULL DEFAULT '',
		strm_path       TEXT    NOT NULL DEFAULT '',
		created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	-- web_sources: where a provider="web" library row came from. See websources.go for
	-- why the page URL lives here and not in a column on items, and for why the MEDIA
	-- url is not stored anywhere at all.
	CREATE TABLE IF NOT EXISTS web_sources (
		id         TEXT     PRIMARY KEY,
		page_url   TEXT     NOT NULL,
		title      TEXT     NOT NULL DEFAULT '',
		uploader   TEXT     NOT NULL DEFAULT '',
		extractor  TEXT     NOT NULL DEFAULT '',
		duration_s INTEGER  NOT NULL DEFAULT 0,
		thumbnail  TEXT     NOT NULL DEFAULT '',
		added_by   TEXT     NOT NULL DEFAULT '',
		added_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_ok_at DATETIME,
		last_error TEXT     NOT NULL DEFAULT ''
	);
	-- livetv_*: IPTV playlists and the channels KEPT from them. See livetv.go.
	CREATE TABLE IF NOT EXISTS livetv_sources (
		id         INTEGER  PRIMARY KEY AUTOINCREMENT,
		url        TEXT     NOT NULL UNIQUE,
		name       TEXT     NOT NULL DEFAULT '',
		genre      TEXT     NOT NULL,
		rating     TEXT     NOT NULL,
		added_by   TEXT     NOT NULL DEFAULT '',
		added_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		fetched_at DATETIME,
		last_error TEXT     NOT NULL DEFAULT ''
	);
	-- An uploaded playlist, gzipped. A URL can be read again; a file cannot.
	CREATE TABLE IF NOT EXISTS livetv_files (
		source_url TEXT PRIMARY KEY,
		data       BLOB NOT NULL
	);
	CREATE TABLE IF NOT EXISTS livetv_channels (
		id         TEXT     PRIMARY KEY,
		source_id  INTEGER  NOT NULL,
		number     INTEGER  NOT NULL UNIQUE,
		name       TEXT     NOT NULL,
		tvg_id     TEXT     NOT NULL DEFAULT '',
		logo       TEXT     NOT NULL DEFAULT '',
		url        TEXT     NOT NULL,
		user_agent TEXT     NOT NULL DEFAULT '',
		referrer   TEXT     NOT NULL DEFAULT '',
		genre      TEXT     NOT NULL,
		rating     TEXT     NOT NULL,
		last_ok_at DATETIME,
		last_error TEXT     NOT NULL DEFAULT '',
		UNIQUE(source_id, url)
	);
	CREATE TABLE IF NOT EXISTS subscriptions (
		id           INTEGER  PRIMARY KEY AUTOINCREMENT,
		tmdb_id      INTEGER  NOT NULL,
		season       INTEGER  NOT NULL,
		title        TEXT     NOT NULL DEFAULT '',
		poster_url   TEXT     NOT NULL DEFAULT '',
		library_name TEXT     NOT NULL DEFAULT '',
		requested_by TEXT     NOT NULL DEFAULT '',
		is_airing    INTEGER  NOT NULL DEFAULT 1,
		last_checked DATETIME,
		created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(tmdb_id, season, requested_by)
	);`)
	if err != nil {
		return err
	}
	if err := s.migrateItemsConstraint(); err != nil {
		return err
	}
	if err := s.migrateSubscriptionOwner(); err != nil {
		return err
	}
	// Additive column migrations. addColumn tolerates ONLY "duplicate column name"
	// (the column already exists from a previous run); any other failure is a real
	// migration error and aborts startup rather than leaving a half-migrated schema
	// that the rest of the code will then read wrong.
	adds := []string{
		`ALTER TABLE items    ADD COLUMN library_name  TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN user_id       INTEGER  NOT NULL DEFAULT 0`,
		`ALTER TABLE items    ADD COLUMN requested_by  TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE items    ADD COLUMN is_private    INTEGER  NOT NULL DEFAULT 0`,
		`ALTER TABLE items    ADD COLUMN poster_url    TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE items    ADD COLUMN magnet        TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE items    ADD COLUMN release_title TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE items    ADD COLUMN stale_since   DATETIME`,
		`ALTER TABLE items    ADD COLUMN season        INTEGER  NOT NULL DEFAULT 0`,
		`ALTER TABLE items    ADD COLUMN episode       INTEGER  NOT NULL DEFAULT 0`,
		`ALTER TABLE queue    ADD COLUMN stage         TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE queue    ADD COLUMN diagnosis     TEXT     NOT NULL DEFAULT ''`,
		// The provider dimension. Every row that exists before this ALTER runs is a
		// TMDB row, so DEFAULT 'tmdb' gives all of them the right answer without
		// rewriting a single one — which matters, because this runs on a live
		// database at startup.
		//
		// provider_id has to default to '' instead of to tmdb_id, because SQLite
		// cannot compute a column default from another column. backfillProviderIdentity
		// below fills it in immediately afterwards, and the ORDER is load-bearing: the
		// unique identity index is rebuilt over (provider, provider_id, …), and while
		// every row still holds provider_id='' that index would see one identity where
		// there are hundreds and refuse to build.
		//
		// It is TEXT, not INTEGER, and that is the entire point of the change: the next
		// provider's stable id is a UUID, and an INTEGER column would coerce
		// "cc5a1adf-…" to 0 without a word of complaint.
		//
		// Note what is NOT here: tmdb_id is not renamed, not retyped and not dropped.
		// Live .strm files carry /play/tv/1622/14/1?t=<hmac> URLs whose HMAC signs
		// "tv:1622:14:1"; touching the TMDB integer would invalidate every one of them.
		`ALTER TABLE items    ADD COLUMN provider      TEXT     NOT NULL DEFAULT 'tmdb'`,
		`ALTER TABLE items    ADD COLUMN provider_id   TEXT     NOT NULL DEFAULT ''`,
		`ALTER TABLE queue    ADD COLUMN provider      TEXT     NOT NULL DEFAULT 'tmdb'`,
		`ALTER TABLE queue    ADD COLUMN provider_id   TEXT     NOT NULL DEFAULT ''`,
		// priority orders the worker's queue: a request somebody made by hand for one
		// title (1) runs before the bulk rows a season request or a subscription enqueues
		// (0). Without it a single re-request waited behind every episode of every season
		// still queued — on the live box, 140 rows.
		`ALTER TABLE queue    ADD COLUMN priority      INTEGER  NOT NULL DEFAULT 0`,
	}
	for _, stmt := range adds {
		if err := s.addColumn(stmt); err != nil {
			return err
		}
	}
	// Must run before the queue dedupe and the identity index below, both of which
	// group on provider_id and would be nonsense while it is still ''.
	if err := s.backfillProviderIdentity(); err != nil {
		return err
	}
	// One-time collapse of duplicate queue rows, then the constraint that makes them
	// impossible. A magnet-override request used to bypass every idempotency check
	// (POST /request), so a client that re-fired on each response could insert tens of
	// thousands of identical rows for one title — the queue list, which is capped at 100
	// rows ordered newest-first, then showed nothing but that one title. The DELETEs run
	// before the index because CREATE UNIQUE INDEX fails outright while duplicates exist.
	//
	// Scope is (identity + requester), not identity alone: ListQueue filters on
	// requested_by, so collapsing two people's requests for the same title into one row
	// would erase the second person's request from their own queue. The flood came from a
	// single account, so per-requester scoping closes it just as completely.
	//
	// In-flight rows keep the OLDEST per identity (it holds the queue position the user
	// actually waited for); terminal rows keep the NEWEST per identity+status (the most
	// recent outcome is the true one).
	//
	// The GROUP BY leads with (provider, provider_id) rather than tmdb_id so that it
	// collapses exactly what the index below refuses to hold, and no more. Grouping on
	// tmdb_id would treat two providers' identically-numbered titles as the same row
	// and delete one of them here, before the index ever got the chance to allow both.
	if _, err := s.db.Exec(
		`DELETE FROM queue WHERE status IN ('pending','processing') AND id NOT IN (
             SELECT MIN(id) FROM queue WHERE status IN ('pending','processing')
             GROUP BY provider,provider_id,media_type,season,episode,requested_by)`); err != nil {
		return fmt.Errorf("collapse duplicate in-flight queue rows: %w", err)
	}
	if _, err := s.db.Exec(
		`DELETE FROM queue WHERE status IN ('done','failed','cancelled') AND id NOT IN (
             SELECT MAX(id) FROM queue WHERE status IN ('done','failed','cancelled')
             GROUP BY provider,provider_id,media_type,season,episode,status,requested_by)`); err != nil {
		return fmt.Errorf("collapse duplicate terminal queue rows: %w", err)
	}
	if err := s.migrateQueueIdentityIndex(); err != nil {
		return err
	}
	if err := s.migrateWebPosterURLs(); err != nil {
		return err
	}
	// The queue tree reads the whole visible queue in ONE aggregate over
	// (tmdb_id, media_type, season) — ListQueueGroups — and then fetches a single
	// title's or season's leaf rows back out — ListQueueFiltered. Before this index the
	// table had no non-unique index at all, so both shapes were a full table scan, and
	// the aggregate paid a temp b-tree on top to group its rows. That is cheap at the
	// healthy 1,591 rows and grows with the table — and the table grows fastest exactly
	// when something has gone wrong, which is when the queue page most needs to load.
	//
	// The column ORDER earns its keep twice. It matches the GROUP BY term order, so
	// SQLite walks the index in group order and drops the temp b-tree for the GROUP BY
	// entirely; and (tmdb_id,media_type,season) is a usable prefix for the scoped leaf
	// query, which filters on precisely those. requested_by sits FOURTH rather than
	// first on purpose: leading with it would index a single user's view well and leave
	// the admin aggregate — which carries no requester predicate at all — back on a full
	// scan. Fourth, it still narrows the leaf query and keeps status adjacent for the
	// active-only filter.
	//
	// Measured on synthetic data at both shapes that matter. At the live one (894 rows,
	// 28 shows and 54 movies) the aggregate is 3.2ms against 3.7ms unindexed — a wash,
	// because at that size nothing is slow. At the flood shape (25,894 rows over the
	// same ~80 titles) it is 40ms against 66ms, and the scoped leaf fetch is where the
	// index really pays: 0.46ms against 3.4ms at 6,800 rows, and it only widens. Adding
	// title/poster_url/created_at to make the index genuinely COVERING was tried and
	// rejected — 60ms against 64ms at 29,800 rows, for a second copy of every title and
	// poster URL on disk.
	if _, err := s.db.Exec(
		`CREATE INDEX IF NOT EXISTS idx_queue_group
             ON queue(tmdb_id,media_type,season,requested_by,status)`); err != nil {
		return fmt.Errorf("create queue grouping index: %w", err)
	}

	// Reset interrupted queue items on restart.
	if _, err := s.db.Exec(
		`UPDATE queue SET status='pending', progress='', stage=? WHERE status='processing'`,
		StageQueued); err != nil {
		return fmt.Errorf("reset interrupted queue items: %w", err)
	}
	// Backfill the stage token for rows written before the column existed, so the UI
	// stepper has something to render for historical items.
	if _, err := s.db.Exec(`UPDATE queue SET stage=status WHERE stage='' AND status IN ('done','failed','cancelled')`); err != nil {
		return fmt.Errorf("backfill queue stage: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE queue SET stage=? WHERE stage='' AND status='pending'`, StageQueued); err != nil {
		return fmt.Errorf("backfill queue stage: %w", err)
	}
	// Backfill season/episode for TV items created before those columns existed.
	if err := s.backfillEpisodeNumbers(); err != nil {
		return err
	}
	// Migrate old single-password setting into the users table.
	return s.migrateAdminUser()
}

// addColumn runs an ALTER TABLE ... ADD COLUMN, treating "column already exists" as
// success and every other error as fatal.
func (s *Store) addColumn(stmt string) error {
	_, err := s.db.Exec(stmt)
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
		return nil // already migrated
	}
	return fmt.Errorf("migration %q: %w", stmt, err)
}

// backfillProviderIdentity gives every pre-existing row a real, canonical identity in
// the new columns: ('tmdb', the decimal spelling of its tmdb_id).
//
// It cannot be folded into the ALTER TABLE — SQLite will not compute a column DEFAULT
// from another column — so the columns land empty and this fills them. Until it has
// run, provider_id is ” on every row, which is not merely incomplete but actively
// wrong: it says all 1,591 queue rows and every library item share one identity. The
// unique index rebuilt just after this would then refuse to build at all, which is the
// good failure; the bad one would be code reading ” as a legitimate key.
//
// Both statements are written to be no-ops on a second run, because migrate() runs on
// EVERY startup, not once.
func (s *Store) backfillProviderIdentity() error {
	// The table names are from this fixed literal list, never from input.
	for _, table := range []string{"items", "queue"} {
		// The ALTER's DEFAULT 'tmdb' covers rows that predate the column. This covers
		// the narrow window in between: a row inserted by a build that had the column
		// but not yet this backfill could have been written with an explicit ''.
		if _, err := s.db.Exec(
			`UPDATE ` + table + ` SET provider='` + ProviderTMDB + `' WHERE provider=''`); err != nil {
			return fmt.Errorf("backfill %s.provider: %w", table, err)
		}
		// Scoped to TMDB rows ON PURPOSE, and the scope is the safety property. An
		// unscoped `WHERE provider_id=''` would, the moment a second provider's row
		// ever reached the table without an id, stamp it with CAST(tmdb_id AS TEXT) —
		// i.e. "0" — and hand it TMDB's zero identity, which is precisely the silent
		// collapse this whole change exists to prevent. reconcileIdentity already
		// refuses to write such a row; this is the second lock on the same door.
		if _, err := s.db.Exec(
			`UPDATE ` + table + ` SET provider_id=CAST(tmdb_id AS TEXT)
             WHERE provider_id='' AND provider='` + ProviderTMDB + `'`); err != nil {
			return fmt.Errorf("backfill %s.provider_id: %w", table, err)
		}
	}
	return nil
}

// migrateQueueIdentityIndex rebuilds idx_queue_active_identity so it keys on the
// provider-qualified identity instead of on tmdb_id alone.
//
// This one CANNOT use CREATE UNIQUE INDEX IF NOT EXISTS, and the reason is worth
// stating plainly: an index of that name already exists on every deployed database, so
// IF NOT EXISTS would quietly keep the OLD tmdb_id-only definition — leaving the fix
// applied on fresh installs and absent on exactly the installs that have data in them.
// So the old index is DROPPED and a new one created.
//
// The drop is guarded by reading the stored DDL rather than run unconditionally. This
// runs on every startup, and rebuilding a unique index over the whole queue table each
// boot is real work for nothing; worse, each rebuild opens a window in which the
// constraint that stops duplicate in-flight rows does not exist.
//
// Why provider has to be IN the key rather than merely stored beside it: two catalogues
// can hand out the same number. If the key stayed (tmdb_id, …) then a second provider's
// title numbered 1622 would collide with TMDB's 1622, and Enqueue's ON CONFLICT DO
// NOTHING would silently hand back the OTHER show's queue row — the user would press
// request and watch nothing happen, or worse, watch the wrong thing resolve.
// migrateWebPosterURLs repoints existing web-source posters at this server's relay.
//
// Rows written before the relay existed hold the SOURCE SITE's CDN URL, and the library card
// renders poster_url directly — so every viewer's browser fetched that image from the tube
// site, from the home address, outside the tunnel. Fixing the write path only helps links
// added afterwards; the ones already in the library keep leaking on every page load until
// this runs.
//
// Scoped to provider='web' with a non-empty provider_id, and idempotent: rows already
// pointing at the relay are left alone by the LIKE guard.
func (s *Store) migrateWebPosterURLs() error {
	_, err := s.db.Exec(`
		UPDATE items
		   SET poster_url = '/api/websources/' || provider_id || '/thumbnail'
		 WHERE provider = 'web'
		   AND provider_id <> ''
		   AND poster_url <> ''
		   AND poster_url NOT LIKE '/api/websources/%'`)
	if err != nil {
		return fmt.Errorf("migrate web poster urls: %w", err)
	}
	return nil
}

func (s *Store) migrateQueueIdentityIndex() error {
	const name = "idx_queue_active_identity"
	var ddl sql.NullString
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&ddl)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("read %s DDL: %w", name, err)
	}
	// Matching on the column name rather than on a schema version number keeps this
	// honest: it asks the database what shape the index actually has.
	if ddl.Valid && strings.Contains(ddl.String, "provider_id") {
		return nil
	}
	if _, err := s.db.Exec(`DROP INDEX IF EXISTS ` + name); err != nil {
		return fmt.Errorf("drop %s: %w", name, err)
	}
	if _, err := s.db.Exec(
		`CREATE UNIQUE INDEX ` + name + `
             ON queue(provider,provider_id,media_type,season,episode,requested_by)
             WHERE status IN ('pending','processing')`); err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	return nil
}

// migrateSubscriptionOwner gives every account its own subscription to a season.
//
// The table was UNIQUE(tmdb_id, season), one subscription for the whole household. A second
// account following the same season took over the first one's row and pointed it at its own
// library, and the first account stopped getting new episodes. Widening the constraint is a
// table rebuild, done in one transaction so that a failure leaves the old table as it was.
func (s *Store) migrateSubscriptionOwner() error {
	var ddl string
	if err := s.db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='subscriptions'`).Scan(&ddl); err != nil {
		return fmt.Errorf("read subscriptions DDL: %w", err)
	}
	if !strings.Contains(ddl, "UNIQUE(tmdb_id, season)") {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful Commit
	if _, err := tx.Exec(`
	CREATE TABLE subscriptions_new (
		id           INTEGER  PRIMARY KEY AUTOINCREMENT,
		tmdb_id      INTEGER  NOT NULL,
		season       INTEGER  NOT NULL,
		title        TEXT     NOT NULL DEFAULT '',
		poster_url   TEXT     NOT NULL DEFAULT '',
		library_name TEXT     NOT NULL DEFAULT '',
		requested_by TEXT     NOT NULL DEFAULT '',
		is_airing    INTEGER  NOT NULL DEFAULT 1,
		last_checked DATETIME,
		created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(tmdb_id, season, requested_by)
	);
	INSERT INTO subscriptions_new (` + subCols + `) SELECT ` + subCols + ` FROM subscriptions;
	DROP TABLE subscriptions;
	ALTER TABLE subscriptions_new RENAME TO subscriptions;`); err != nil {
		return fmt.Errorf("give each account its own subscriptions: %w", err)
	}
	return tx.Commit()
}

// migrateAdminUser promotes the old dashboard_password_hash setting into a proper
// admin User row so the new multi-user system is backward-compatible.
func (s *Store) migrateAdminUser() error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return fmt.Errorf("count users: %w", err)
	}
	if n > 0 {
		return nil // users table already populated
	}
	hash, err := s.GetSetting("dashboard_password_hash")
	if err != nil {
		return fmt.Errorf("read legacy password hash: %w", err)
	}
	if hash == "" {
		return nil // fresh install — setup page will create the first user
	}
	if _, err := s.db.Exec(
		`INSERT INTO users (username, password_hash, auth_source, is_admin) VALUES ('admin', ?, 'local', 1)`,
		hash,
	); err != nil {
		return fmt.Errorf("migrate admin user: %w", err)
	}
	// Only drop the legacy setting once the user row above committed — otherwise a
	// failure here would leave the install with no credentials at all.
	if _, err := s.db.Exec(`DELETE FROM settings WHERE key='dashboard_password_hash'`); err != nil {
		return fmt.Errorf("clear legacy password hash: %w", err)
	}
	return nil
}

func (s *Store) migrateItemsConstraint() error {
	// SQLite UNIQUE table constraints create autoindexes with sql=NULL in sqlite_master,
	// so we check the table DDL directly instead of looking for an explicit index entry.
	var ddl string
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='items'`).Scan(&ddl)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("read items DDL: %w", err)
	}
	if strings.Contains(ddl, "UNIQUE(strm_path)") || strings.Contains(ddl, "UNIQUE (strm_path)") {
		return nil
	}
	_, err = s.db.Exec(`
	CREATE TABLE IF NOT EXISTS items_new (
		id           INTEGER  PRIMARY KEY AUTOINCREMENT,
		tmdb_id      INTEGER  NOT NULL,
		media_type   TEXT     NOT NULL,
		title        TEXT     NOT NULL,
		year         TEXT     NOT NULL,
		info_hash    TEXT     NOT NULL DEFAULT '',
		file_index   INTEGER  NOT NULL DEFAULT 0,
		strm_path    TEXT     NOT NULL DEFAULT '',
		status       TEXT     NOT NULL DEFAULT 'requested',
		seeders      INTEGER  NOT NULL DEFAULT 0,
		updated      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		library_name TEXT     NOT NULL DEFAULT '',
		UNIQUE(strm_path)
	);
	INSERT OR IGNORE INTO items_new
		SELECT id,tmdb_id,media_type,title,year,info_hash,file_index,strm_path,status,seeders,updated,'' FROM items;
	DROP TABLE items;
	ALTER TABLE items_new RENAME TO items;
	`)
	return err
}

// ── Users ────────────────────────────────────────────────────────────────────

func (s *Store) CreateUser(u *User) error {
	_, err := s.db.Exec(
		`INSERT INTO users (username, password_hash, jellyfin_user_id, auth_source, is_admin)
		 VALUES (?, ?, ?, ?, ?)`,
		u.Username, u.PasswordHash, u.JellyfinUserID, u.AuthSource, boolToInt(u.IsAdmin),
	)
	return err
}

func (s *Store) GetUserByUsername(username string) (*User, error) {
	row := s.db.QueryRow(
		`SELECT id, username, password_hash, jellyfin_user_id, auth_source, is_admin, created_at
		 FROM users WHERE username=?`, username)
	return scanUser(row)
}

func (s *Store) GetUserByID(id int64) (*User, error) {
	row := s.db.QueryRow(
		`SELECT id, username, password_hash, jellyfin_user_id, auth_source, is_admin, created_at
		 FROM users WHERE id=?`, id)
	return scanUser(row)
}

func (s *Store) ListUsers() ([]*User, error) {
	rows, err := s.db.Query(
		`SELECT id, username, password_hash, jellyfin_user_id, auth_source, is_admin, created_at
		 FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *Store) UpdateUser(u *User) error {
	_, err := s.db.Exec(
		`UPDATE users SET username=?, password_hash=?, jellyfin_user_id=?, auth_source=?, is_admin=? WHERE id=?`,
		u.Username, u.PasswordHash, u.JellyfinUserID, u.AuthSource, boolToInt(u.IsAdmin), u.ID,
	)
	return err
}

func (s *Store) DeleteUser(id int64) error {
	_, err := s.db.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

// ── Sessions ─────────────────────────────────────────────────────────────────

func (s *Store) CreateSession(token string, userID int64, expires time.Time) error {
	_, err := s.db.Exec(`INSERT INTO sessions(token, user_id, expires) VALUES(?,?,?)`, token, userID, expires)
	return err
}

// GetSessionUser returns the User associated with a valid (non-expired) session token.
func (s *Store) GetSessionUser(token string) (*User, bool) {
	var userID int64
	var exp time.Time
	err := s.db.QueryRow(`SELECT user_id, expires FROM sessions WHERE token=?`, token).Scan(&userID, &exp)
	if err != nil || time.Now().After(exp) {
		return nil, false
	}
	user, err := s.GetUserByID(userID)
	if err != nil || user == nil {
		return nil, false
	}
	return user, true
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token=?`, token)
	return err
}

func (s *Store) PurgeSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE expires < ?`, time.Now())
	return err
}

// DeleteSessionsForUser invalidates every session belonging to a user. Called on a
// password change so a stolen cookie cannot outlive the credential it was issued for.
// keepToken (may be empty) is preserved so the user changing their own password is
// not logged out of the tab they are using.
func (s *Store) DeleteSessionsForUser(userID int64, keepToken string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id=? AND token<>?`, userID, keepToken)
	return err
}

// ── Items ─────────────────────────────────────────────────────────────────────

// Upsert writes a library item, keyed on strm_path.
//
// It reconciles the row's identity FIRST, in place, so the caller's struct and the
// stored row cannot disagree about who this is. A caller that filled in only TMDBID
// (which is every caller in cmd/orchestrator) gets provider/provider_id derived for
// free; a caller that filled in only the provider pair gets TMDBID recovered; a caller
// that filled in two contradictory identities gets an error instead of a row that two
// different lookups would each claim to own.
func (s *Store) Upsert(item *Item) error {
	if err := reconcileIdentity(&item.Provider, &item.ProviderID, &item.TMDBID); err != nil {
		return err
	}
	_, err := s.db.Exec(`
	INSERT INTO items (tmdb_id, media_type, title, year, info_hash, file_index, strm_path, library_name, status, seeders, updated, requested_by, is_private, poster_url, magnet, release_title, stale_since, season, episode, provider, provider_id)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(strm_path) DO UPDATE SET
		tmdb_id=excluded.tmdb_id, provider=excluded.provider, provider_id=excluded.provider_id,
		media_type=excluded.media_type,
		title=excluded.title, year=excluded.year, info_hash=excluded.info_hash,
		file_index=excluded.file_index, library_name=excluded.library_name,
		status=excluded.status, seeders=excluded.seeders, updated=excluded.updated,
		requested_by=COALESCE(NULLIF(excluded.requested_by,''), requested_by),
		is_private=excluded.is_private,
		poster_url=COALESCE(NULLIF(excluded.poster_url,''), poster_url),
		magnet=COALESCE(NULLIF(excluded.magnet,''), magnet),
		release_title=COALESCE(NULLIF(excluded.release_title,''), release_title),
		stale_since=excluded.stale_since,
		season=excluded.season, episode=excluded.episode`,
		item.TMDBID, item.MediaType, item.Title, item.Year,
		item.InfoHash, item.FileIndex, item.StrmPath, item.LibraryName,
		item.Status, item.Seeders, item.Updated, item.RequestedBy, boolToInt(item.IsPrivate),
		item.PosterURL, item.Magnet, item.ReleaseTitle, item.StaleSince, item.Season, item.Episode,
		item.Provider, item.ProviderID,
	)
	return err
}

// DeleteItem removes an item row entirely (user-initiated removal, not expiry).
func (s *Store) DeleteItem(strmPath string) error {
	_, err := s.db.Exec(`DELETE FROM items WHERE strm_path=?`, strmPath)
	return err
}

// MarkStale flags an item as expired, recording stale_since if not already set.
func (s *Store) MarkStale(strmPath string) error {
	_, err := s.db.Exec(
		`UPDATE items SET status='stale', stale_since=COALESCE(stale_since, ?), updated=? WHERE strm_path=?`,
		time.Now(), time.Now(), strmPath)
	return err
}

// ItemsByTMDB returns all items for a TMDB show/movie (used for series removal). It is
// the TMDB-shaped wrapper over ItemsByTitle, kept so cmd/orchestrator's call sites are
// untouched by the provider change.
func (s *Store) ItemsByTMDB(tmdbID int, mediaType string) ([]*Item, error) {
	return s.ItemsByTitle(ProviderTMDB, strconv.Itoa(tmdbID), mediaType)
}

// ItemsByTitle returns every episode/movie row belonging to one provider-qualified
// title. Matching on (provider, provider_id) rather than tmdb_id is what stops a
// "remove this show" from also removing another catalogue's show that happens to carry
// the same number.
func (s *Store) ItemsByTitle(provider, providerID, mediaType string) ([]*Item, error) {
	if provider == "" {
		provider = ProviderTMDB
	}
	return s.queryItems(
		`SELECT `+itemCols+` FROM items WHERE provider=? AND provider_id=? AND media_type=?`,
		provider, providerID, mediaType)
}

// VisibleItemsByTitle returns the rows of one provider-qualified title that the viewer
// may see. It is the gated counterpart of ItemsByTitle, for the bulk removal handlers.
//
// The gate belongs in the QUERY rather than in the loop that follows it, because those
// handlers report how many rows they removed and how many they skipped. A row filtered
// out here is absent; a row filtered out in the handler's loop would be counted as
// "skipped", and a skipped count is a measurement of a library the caller was told does
// not exist.
func (s *Store) VisibleItemsByTitle(provider, providerID, mediaType string, v Viewer) ([]*Item, error) {
	if provider == "" {
		provider = ProviderTMDB
	}
	q := `SELECT ` + itemCols + ` FROM items WHERE provider=? AND provider_id=? AND media_type=?`
	args := []any{provider, providerID, mediaType}
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		q += ` AND ` + scope
		args = append(args, scopeArgs...)
	}
	return s.queryItems(q, args...)
}

// VisibleItemsByTMDB is VisibleItemsByTitle for a TMDB integer id.
func (s *Store) VisibleItemsByTMDB(tmdbID int, mediaType string, v Viewer) ([]*Item, error) {
	return s.VisibleItemsByTitle(ProviderTMDB, strconv.Itoa(tmdbID), mediaType, v)
}

// ItemsByProvider returns every row registered under one provider, newest first.
//
// It exists for the external ingest API, whose whole model is that a provider owns a
// namespace: the daemon that registered these rows is the only thing that can refresh
// them, so it needs to be able to ask what it has already put here. Scoping the answer
// to the provider is the point — a caller holding the ingest secret for "anidb" has no
// business enumerating the TMDB library, and a query that took no provider would let it.
//
// This is deliberately NOT visibility-filtered. There is no Viewer: the caller is a
// daemon authenticated by a server-held shared secret, not a logged-in person, so there
// is no per-user library grant to apply. The gate that matters for it is the one on the
// WRITE side, which refuses to register into a library that is not configured.
func (s *Store) ItemsByProvider(provider string) ([]*Item, error) {
	if provider == "" {
		provider = ProviderTMDB
	}
	return s.queryItems(
		`SELECT `+itemCols+` FROM items WHERE provider=? ORDER BY updated DESC`, provider)
}

// ItemsByProviderID returns every row of one provider-qualified title, across BOTH
// media types.
//
// ItemsByTitle already does this for a known media type, and every internal caller has
// one because it came from a /play route that spelled it. The ingest API's delete does
// not: "unregister this id" is the natural shape of a DELETE on an item URL, and making
// the caller restate whether the thing it is deleting is a movie or a series would turn
// a successful delete into a silent no-op whenever it got that wrong.
func (s *Store) ItemsByProviderID(provider, providerID string) ([]*Item, error) {
	if provider == "" {
		provider = ProviderTMDB
	}
	return s.queryItems(
		`SELECT `+itemCols+` FROM items WHERE provider=? AND provider_id=?`,
		provider, providerID)
}

// GetEpisode returns a specific TMDB TV episode item (used for per-episode removal).
func (s *Store) GetEpisode(tmdbID, season, episode int) (*Item, error) {
	return s.GetByProviderIdentity(TMDBIdentity(tmdbID, "tv", season, episode))
}

// CountByHash returns how many item rows (any status) reference a given info hash.
// Used to decide whether dropping a torrent is safe (season packs share a hash).
func (s *Store) CountByHash(hash string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM items WHERE info_hash=?`, hash).Scan(&n)
	return n, err
}

// backfillEpisodeNumbers parses S##E## out of the title for TV items that have
// season/episode still at 0 (rows created before those columns existed).
func (s *Store) backfillEpisodeNumbers() error {
	rows, err := s.db.Query(`SELECT id, title FROM items WHERE media_type='tv' AND season=0 AND episode=0`)
	if err != nil {
		return fmt.Errorf("backfill episode numbers: %w", err)
	}
	type upd struct {
		id            int64
		season, epNum int
	}
	var updates []upd
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			rows.Close()
			return fmt.Errorf("backfill episode numbers: %w", err)
		}
		if m := sxxeyy.FindStringSubmatch(title); m != nil {
			sn, _ := strconv.Atoi(m[1])
			en, _ := strconv.Atoi(m[2])
			if sn > 0 && en > 0 {
				updates = append(updates, upd{id, sn, en})
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("backfill episode numbers: %w", err)
	}
	rows.Close()
	for _, u := range updates {
		if _, err := s.db.Exec(`UPDATE items SET season=?, episode=? WHERE id=?`, u.season, u.epNum, u.id); err != nil {
			return fmt.Errorf("backfill episode numbers: %w", err)
		}
	}
	return nil
}

// EpisodeActive reports whether a TV episode is already ready in ANY library or
// already pending/processing in the queue — used to skip redundant enqueues. It is the
// library-blind view; a request made for a person asks VisibleEpisodeActive.
// On a DB error it reports true (fail CLOSED): skipping a possible duplicate is
// strictly safer than enqueuing a second copy of an episode we may already have.
func (s *Store) EpisodeActive(tmdbID, season, episode int) (bool, error) {
	return s.ProviderEpisodeActive(ProviderTMDB, strconv.Itoa(tmdbID), season, episode)
}

// ProviderEpisodeActive is EpisodeActive keyed on a provider-qualified title id.
func (s *Store) ProviderEpisodeActive(provider, providerID string, season, episode int) (bool, error) {
	return s.episodeActive(provider, providerID, season, episode, Viewer{IsAdmin: true})
}

// VisibleEpisodeActive is EpisodeActive for the libraries the viewer may see. An episode
// that is only in a hidden library, or only on its way into one, is absent for them: it
// must be fetched into a library they can use, and the "already there" count a season
// request answers with must not include it.
func (s *Store) VisibleEpisodeActive(tmdbID, season, episode int, v Viewer) (bool, error) {
	return s.episodeActive(ProviderTMDB, strconv.Itoa(tmdbID), season, episode, v)
}

// episodeActive is the one body behind the three above, so the rule cannot drift.
//
// Neither query filters on media_type, which is deliberate and matches the behaviour
// this had before providers existed: an episode number is only ever non-zero on TV
// rows, so the season/episode predicate already excludes movies.
func (s *Store) episodeActive(provider, providerID string, season, episode int, v Viewer) (bool, error) {
	if provider == "" {
		provider = ProviderTMDB
	}
	args := []any{provider, providerID, season, episode}
	and := ""
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		and = ` AND ` + scope
		args = append(args, scopeArgs...)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM items
         WHERE provider=? AND provider_id=? AND season=? AND episode=? AND status='ready'`,
		`SELECT COUNT(*) FROM queue
         WHERE provider=? AND provider_id=? AND season=? AND episode=? AND status IN ('pending','processing')`,
	} {
		var n int
		if err := s.db.QueryRow(q+and, args...).Scan(&n); err != nil {
			return true, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// SetPrivate toggles the is_private flag on an item by strm path.
func (s *Store) SetPrivate(strmPath string, private bool) error {
	_, err := s.db.Exec(`UPDATE items SET is_private=? WHERE strm_path=?`, boolToInt(private), strmPath)
	return err
}

// GetStatusByTMDBIDs returns the best-status item per TMDB id, filtered to what the
// viewer may see. This endpoint feeds the search-result badges and was previously
// UNFILTERED, so a private item's existence, title and library leaked to anyone who
// guessed its TMDB id.
//
// It is the sharpest library leak in the whole read surface and needs the gate more than
// the list does: the response literally names the library each id lives in, and the
// caller chooses the ids. Without the library predicate a child could paste a list of
// TMDB ids and read back "this one is in Adults" for each — the exact map of a library
// they were told does not exist.
func (s *Store) GetStatusByTMDBIDs(ids []int, v Viewer) (map[int]Item, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	// provider is pinned to TMDB because the whole method is TMDB-shaped: it takes
	// TMDB integers and returns a map keyed on them. Without the predicate a future
	// provider's row would be matched by its tmdb_id column — which is 0 on every such
	// row — and a caller asking about TMDB id 0 would be handed somebody else's item.
	args := make([]any, 0, len(ids)+3)
	args = append(args, ProviderTMDB)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	where := ""
	if !v.IsAdmin {
		where = ` AND (is_private=0 OR (requested_by=? AND ?<>''))`
		args = append(args, v.Username, v.Username)
	}
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		where += ` AND ` + scope
		args = append(args, scopeArgs...)
	}
	q := fmt.Sprintf(
		`SELECT `+itemCols+` FROM items WHERE provider=? AND tmdb_id IN (%s)%s
		 ORDER BY CASE status WHEN 'ready' THEN 0 WHEN 'stale' THEN 1 WHEN 'error' THEN 2 ELSE 3 END`,
		strings.Join(placeholders, ","), where,
	)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]Item)
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			continue
		}
		if _, exists := out[item.TMDBID]; !exists {
			out[item.TMDBID] = *item
		}
	}
	return out, rows.Err()
}

// ItemsNeedingPosters returns items whose poster_url is empty, so a backfill
// goroutine can fetch them from TMDB and call SetPosterURL.
func (s *Store) ItemsNeedingPosters() ([]*Item, error) {
	rows, err := s.db.Query(`SELECT ` + itemCols + ` FROM items WHERE poster_url='' AND status IN ('ready','stale') LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*Item
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// SetPosterURL updates only the poster_url field for a given item ID.
func (s *Store) SetPosterURL(id int64, url string) error {
	_, err := s.db.Exec(`UPDATE items SET poster_url=? WHERE id=?`, url, id)
	return err
}

// CountReadyByHashExcept counts ready items sharing an info hash, excluding one strm path.
// Used on playback-stop to decide whether ANY OTHER live item (e.g. another episode from
// the same season pack) still needs the torrent before we drop it from TorrServer. The
// stopped item itself stays 'ready', so it must be excluded from this count.
func (s *Store) CountReadyByHashExcept(hash, strmPath string) (int, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM items WHERE info_hash=? AND status='ready' AND strm_path<>?`,
		hash, strmPath).Scan(&n)
	return n, err
}

func (s *Store) GetByHash(hash string) (*Item, error) {
	row := s.db.QueryRow(`SELECT `+itemCols+` FROM items WHERE info_hash=?`, hash)
	return scanItem(row)
}

// GetByIdentity looks an item up by its stable TMDB identity (TMDB id + type +
// season/episode; season/episode are 0 for movies). This is the key the Resolve-at-Play
// handler uses to map a /play/... URL back to its library row.
//
// The signature is unchanged on purpose. A /play/tv/1622/14/1 URL sitting in a live
// .strm file carries a TMDB integer and nothing else, so the handler that parses it has
// nothing else to pass — and the HMAC over "tv:1622:14:1" means those URLs cannot be
// reshaped without reissuing every token in the library. TMDB URLs therefore stay TMDB
// URLs, and this wrapper turns one into the provider-qualified key the store matches on.
func (s *Store) GetByIdentity(tmdbID int, mediaType string, season, episode int) (*Item, error) {
	return s.GetByProviderIdentity(TMDBIdentity(tmdbID, mediaType, season, episode))
}

// GetByProviderIdentity looks an item up by its full provider-qualified identity. A miss
// is (nil, nil), never an error — every caller branches on that.
func (s *Store) GetByProviderIdentity(id Identity) (*Item, error) {
	id = id.canonical()
	row := s.db.QueryRow(
		`SELECT `+itemCols+` FROM items
         WHERE provider=? AND provider_id=? AND media_type=? AND season=? AND episode=?`,
		id.Provider, id.ProviderID, id.MediaType, id.Season, id.Episode)
	return scanItem(row)
}

func (s *Store) GetByStrmPath(path string) (*Item, error) {
	row := s.db.QueryRow(`SELECT `+itemCols+` FROM items WHERE strm_path=?`, path)
	return scanItem(row)
}

// ── Visibility ────────────────────────────────────────────────────────────────
//
// There used to be ONE parameter pair (viewerUsername, isAdmin) with the rule
// "empty username == admin". That sentinel was meant only for the background job
// caller, but the HTTP layer passed "" for an *unauthenticated* viewer too — so an
// anonymous LAN visitor was treated as an admin and could read private items that
// a logged-in non-admin correctly could not. Logging out granted access that
// logging in denied.
//
// The sentinel is gone. The job path calls the explicit ListAll* methods; the HTTP
// path calls the List* methods, where an empty viewer means ANONYMOUS and always
// takes the most restrictive branch.

// ListAllItems returns every managed item regardless of privacy — the BACKGROUND JOB
// view. It must never be reached from an HTTP handler.
func (s *Store) ListAllItems() ([]*Item, error) {
	return s.queryItems(`SELECT ` + itemCols + ` FROM items WHERE status IN ('ready','stale')`)
}

// ListVisible returns library items visible to the given viewer. Includes both
// 'ready' (live) and 'stale' (expired but revivable) items — stale items are the
// user's request history and surface in the UI with an "Expired" badge.
//
// An anonymous Viewer (the zero value) sees public items in no named library, which
// after the library gate means: nothing, on any install that has libraries configured.
//
// TWO independent predicates, ANDed, and they must stay independent. The privacy one
// asks "may this person see this ITEM"; the library one asks "may this person see this
// LIBRARY at all". Collapsing them into one would let either weaken the other — an owner
// would drag their own private item out of a library they cannot see, or a public item
// would escape a hidden library because nobody marked it private.
func (s *Store) ListVisible(v Viewer) ([]*Item, error) {
	if v.IsAdmin {
		return s.ListAllItems()
	}
	// The `?<>''` guard makes the anonymous case (Username=="") collapse to
	// "public items only" instead of matching rows whose requested_by is blank.
	q := `SELECT ` + itemCols + ` FROM items
		 WHERE status IN ('ready','stale') AND (is_private=0 OR (requested_by=? AND ?<>''))`
	args := []any{v.Username, v.Username}
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		q += ` AND ` + scope
		args = append(args, scopeArgs...)
	}
	return s.queryItems(q, args...)
}

func (s *Store) queryItems(q string, args ...any) ([]*Item, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*Item
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ── Settings ──────────────────────────────────────────────────────────────────

func (s *Store) GetSetting(key string) (string, error) {
	var val string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return val, err
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ── Scanners ──────────────────────────────────────────────────────────────────

type scanner interface {
	Scan(dest ...any) error
}

func scanItem(s scanner) (*Item, error) {
	var item Item
	var isPrivate int
	var staleSince sql.NullTime
	err := s.Scan(&item.ID, &item.TMDBID, &item.MediaType, &item.Title, &item.Year,
		&item.InfoHash, &item.FileIndex, &item.StrmPath, &item.LibraryName,
		&item.Status, &item.Seeders, &item.Updated, &item.RequestedBy, &isPrivate, &item.PosterURL,
		&item.Magnet, &item.ReleaseTitle, &staleSince, &item.Season, &item.Episode,
		&item.Provider, &item.ProviderID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	identityOnRead(&item.Provider, &item.ProviderID, item.TMDBID)
	item.IsPrivate = isPrivate == 1
	if staleSince.Valid {
		item.StaleSince = &staleSince.Time
	}
	return &item, nil
}

func scanUser(s scanner) (*User, error) {
	var u User
	var isAdmin int
	err := s.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.JellyfinUserID, &u.AuthSource, &isAdmin, &u.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.IsAdmin = isAdmin == 1
	return &u, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ── Queue ─────────────────────────────────────────────────────────────────────

// queueCols is the canonical SELECT column list for QueueItem rows.
// queueCols is the canonical SELECT column list for QueueItem rows. provider/provider_id
// are APPENDED rather than placed beside tmdb_id: scanQueueItem reads positionally.
const queueCols = `id,tmdb_id,media_type,title,year,poster_url,season,episode,library_name,
                   requested_by,magnet_override,status,progress,stage,error_msg,info_hash,strm_path,
                   diagnosis,created_at,updated_at,provider,provider_id`

func scanQueueItem(sc scanner) (*QueueItem, error) {
	var item QueueItem
	err := sc.Scan(
		&item.ID, &item.TMDBID, &item.MediaType, &item.Title, &item.Year, &item.PosterURL,
		&item.Season, &item.Episode, &item.LibraryName, &item.RequestedBy, &item.MagnetOverride,
		&item.Status, &item.Progress, &item.Stage, &item.ErrorMsg, &item.InfoHash, &item.StrmPath,
		&item.Diagnosis, &item.CreatedAt, &item.UpdatedAt, &item.Provider, &item.ProviderID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	identityOnRead(&item.Provider, &item.ProviderID, item.TMDBID)
	return &item, nil
}

// Enqueue inserts a queue row, or returns the id of the in-flight row that already
// covers this identity. The ON CONFLICT clause pairs with idx_queue_active_identity,
// so a duplicate can never be created even if a caller skips the handler-level checks
// — this is the backstop that the magnet-override path used to have no equivalent of.
//
// It reconciles the row's identity first (see Upsert), so a caller building a bare
// QueueItem{TMDBID: n} literal gets provider/provider_id filled in and lands on the
// right side of the unique index without knowing the index changed shape.
func (s *Store) Enqueue(item *QueueItem) (int64, error) {
	if err := reconcileIdentity(&item.Provider, &item.ProviderID, &item.TMDBID); err != nil {
		return 0, err
	}
	res, err := s.db.Exec(
		`INSERT INTO queue (tmdb_id,provider,provider_id,media_type,title,year,poster_url,season,episode,library_name,requested_by,magnet_override,stage,priority)
         VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
         ON CONFLICT DO NOTHING`,
		item.TMDBID, item.Provider, item.ProviderID, item.MediaType, item.Title, item.Year, item.PosterURL,
		item.Season, item.Episode, item.LibraryName, item.RequestedBy, item.MagnetOverride, StageQueued, item.Priority,
	)
	if err != nil {
		return 0, err
	}
	// DO NOTHING leaves LastInsertId pointing at some earlier insert, so it must never
	// be trusted without checking that a row was actually written.
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		existing, err := s.ActiveQueueItemByIdentity(item.Identity(), item.RequestedBy)
		if err != nil {
			return 0, fmt.Errorf("read incumbent queue row: %w", err)
		}
		if existing != nil {
			return existing.ID, nil
		}
		return 0, fmt.Errorf("queue insert conflicted but no in-flight row found for %s:%s",
			item.Provider, item.ProviderID)
	}
	return res.LastInsertId()
}

// RequeueWithMagnet repoints an in-flight queue row at a different release and resets
// it to pending, so "pick this exact release instead" re-resolves the row the user is
// already watching rather than inserting a second one beside it.
func (s *Store) RequeueWithMagnet(id int64, magnet string) error {
	_, err := s.db.Exec(
		`UPDATE queue SET magnet_override=?, status='pending', stage=?, progress='', error_msg='',
             updated_at=CURRENT_TIMESTAMP WHERE id=?`, magnet, StageQueued, id)
	return err
}

// NextPending atomically claims the next pending queue item by marking it processing:
// hand-made requests first (priority), then oldest first.
func (s *Store) NextPending() (*QueueItem, error) {
	item, err := scanQueueItem(s.db.QueryRow(
		`SELECT ` + queueCols + ` FROM queue WHERE status='pending' ORDER BY priority DESC, created_at, id LIMIT 1`))
	if err != nil || item == nil {
		return nil, err
	}
	if _, err := s.db.Exec(
		`UPDATE queue SET status='processing', stage=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		StageIndexing, item.ID); err != nil {
		// The claim did not commit. Returning the item anyway would let a restart
		// double-process it, so report the failure and let the worker retry later.
		return nil, fmt.Errorf("claim queue item %d: %w", item.ID, err)
	}
	item.Status = "processing"
	item.Stage = StageIndexing
	return item, nil
}

// UpdateQueue writes the worker's view of a row back — EXCEPT onto a row that has been
// cancelled. The worker holds its own copy of the row for the minutes a resolve takes, and
// writing that copy back unconditionally turned a cancelled row into 'processing' again on
// the next progress tick, and into 'done' at the end. Cancellation is a decision a person
// made; nothing the worker learns afterwards outranks it.
func (s *Store) UpdateQueue(item *QueueItem) error {
	_, err := s.db.Exec(
		`UPDATE queue SET status=?,progress=?,stage=?,error_msg=?,info_hash=?,strm_path=?,diagnosis=?,
		 updated_at=CURRENT_TIMESTAMP WHERE id=? AND status<>'cancelled'`,
		item.Status, item.Progress, item.Stage, item.ErrorMsg, item.InfoHash, item.StrmPath,
		item.Diagnosis, item.ID,
	)
	return err
}

// GetQueueItem is the UNFILTERED read, for the queue worker and other background code
// that has no viewer and must see every row. It must never be reached from an HTTP
// handler — the HTTP path is VisibleQueueItem below. This is the same ListAll*/List*
// split the rest of this file uses, and for the same reason: "the job view" and "a
// person's view" are different questions and should not share one function with a
// sentinel argument.
func (s *Store) GetQueueItem(id int64) (*QueueItem, error) {
	return scanQueueItem(s.db.QueryRow(`SELECT `+queueCols+` FROM queue WHERE id=?`, id))
}

// VisibleQueueItem returns one queue row only if the viewer may see it, and (nil, nil)
// otherwise — the SAME answer as for a row that does not exist.
//
// Indistinguishability is the whole design here. The caller (GET /api/queue/{id}/diagnosis)
// turns nil into a 404, so "not yours", "in a library you cannot see" and "never existed"
// are one response. A 403 that meant "this exists but is not for you" would hand a child
// a working oracle over the id space: walk the integers, collect the 403s, and you have
// counted a hidden library without ever being allowed to read it.
func (s *Store) VisibleQueueItem(id int64, v Viewer) (*QueueItem, error) {
	if v.IsAdmin {
		return s.GetQueueItem(id)
	}
	if v.Username == "" {
		return nil, nil
	}
	scope, scopeArgs := v.libraryScope()
	args := append([]any{id, v.Username}, scopeArgs...)
	return scanQueueItem(s.db.QueryRow(
		`SELECT `+queueCols+` FROM queue WHERE id=? AND requested_by=? AND `+scope, args...))
}

const (
	// queueListLimit caps the flat, unscoped queue list. It is a DISPLAY cap and never
	// a safety one — and it is worth being precise about what it does not do. When the
	// duplicate-insert bug (see idx_queue_active_identity in migrate) put 26,187 rows
	// in the table for a single movie, the newest hundred were all that movie, so none
	// of the user's 28 shows could appear on the queue page at all. A cap on a flat
	// newest-first list cannot survive a lopsided queue; the grouped tree below is the
	// actual answer, because it summarises EVERY row — 894 of them on the live
	// deployment, or 25,894 during the flood — in the same 82 titles either way.
	queueListLimit = 100
	// queueScopedLimit caps a fetch narrowed to one title. It can afford to be far
	// higher because such a result is bounded by an episode count rather than by the
	// size of the table.
	queueScopedLimit = 500
)

// QueueFilter narrows ListQueueFiltered to one branch of the grouped tree, so the UI
// can expand a single season and pull just that season's rows instead of the whole
// queue. The zero value filters nothing and yields exactly the list the queue page has
// always shown.
type QueueFilter struct {
	TMDBID    int    // 0 = any title
	MediaType string // "" = any; otherwise "movie" | "tv"
	// Season is consulted ONLY when SeasonSet is true. Season 0 is a REAL value — every
	// movie row carries it and so do TV specials — so "no season filter" cannot be
	// spelled as Season == 0 and needs the companion flag.
	Season     int
	SeasonSet  bool
	ActiveOnly bool // pending|processing only
}

// scoped reports whether the filter pins a single title. That, and only that, bounds a
// result by an episode count instead of by the size of the queue, which is what makes
// the higher row limit safe. ActiveOnly alone does not qualify: a queue can hold any
// number of pending rows.
func (f QueueFilter) scoped() bool { return f.TMDBID != 0 }

// ListQueue returns queue rows visible to the caller. An anonymous Viewer sees nothing
// — a queue row is a named person's viewing request.
func (s *Store) ListQueue(v Viewer) ([]*QueueItem, error) {
	return s.ListQueueFiltered(v, QueueFilter{})
}

// ListQueueFiltered is ListQueue with the grouped tree's filters applied. Both go
// through this one body deliberately, so the visibility rule cannot drift between
// them: ANONYMOUS sees nothing, a named user sees only their own rows, an admin sees
// everything. A filter can only ever NARROW what the caller was already allowed to see
// — passing a TMDBID never reaches another person's rows.
//
// The library gate applies here as well as to the library list, and it has to. A queue
// row carries library_name, and the flat feed serialises it: a user whose access to
// "Adults" was revoked would otherwise keep reading that library's name off their own
// historical rows, which is precisely the "invisible everywhere, not merely in one list"
// property this feature exists to provide.
func (s *Store) ListQueueFiltered(v Viewer, f QueueFilter) ([]*QueueItem, error) {
	var (
		where []string
		args  []any
	)
	if !v.IsAdmin {
		if v.Username == "" {
			return nil, nil
		}
		where = append(where, `requested_by=?`)
		args = append(args, v.Username)
	}
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		where = append(where, scope)
		args = append(args, scopeArgs...)
	}
	if f.TMDBID != 0 {
		where = append(where, `tmdb_id=?`)
		args = append(args, f.TMDBID)
	}
	if f.MediaType != "" {
		where = append(where, `media_type=?`)
		args = append(args, f.MediaType)
	}
	if f.SeasonSet {
		where = append(where, `season=?`)
		args = append(args, f.Season)
	}
	if f.ActiveOnly {
		where = append(where, `status IN ('pending','processing')`)
	}
	q := `SELECT ` + queueCols + ` FROM queue`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	// Ordering follows the caller's intent. The unscoped list is a feed and stays
	// newest-first exactly as before; a scoped fetch is one season being expanded in
	// the tree, where the user expects episode order rather than request order.
	if f.scoped() {
		q += ` ORDER BY season, episode, created_at DESC LIMIT ?`
		args = append(args, queueScopedLimit)
	} else {
		q += ` ORDER BY created_at DESC LIMIT ?`
		args = append(args, queueListLimit)
	}
	return s.queryQueue(q, args...)
}

// ListAllQueue returns every queue row — the BACKGROUND JOB view, never an HTTP one.
func (s *Store) ListAllQueue() ([]*QueueItem, error) {
	return s.queryQueue(`SELECT ` + queueCols + ` FROM queue ORDER BY created_at DESC`)
}

func (s *Store) queryQueue(q string, args ...any) ([]*QueueItem, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*QueueItem
	for rows.Next() {
		item, err := scanQueueItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ── Queue: the grouped tree ───────────────────────────────────────────────────
//
// The queue page cannot be a flat list. The user runs 28 shows and 844 episodes; at
// the peak of the duplicate-insert bug the table held 26,187 rows, and serving them
// flat was 15.7MB of JSON. Ordering them newest-first and cutting at a hundred does
// not help either — that is precisely how a single flooding movie hid every show the
// user owned. So the aggregation happens HERE, in one GROUP BY, and what crosses the
// wire is roughly one row per title-and-season no matter how large the table gets.
//
// JSON names are snake_case and LOCKED by the API contract (§1), same as Item and
// QueueItem above.

// QueueCounts is one group's status histogram. The five named buckets are the closed
// set of queue statuses (see QueueItem.Status).
type QueueCounts struct {
	Pending    int `json:"pending"`
	Processing int `json:"processing"`
	Done       int `json:"done"`
	Failed     int `json:"failed"`
	Cancelled  int `json:"cancelled"`
	// Total is COUNT(*) over the group and Active is pending+processing. Both are
	// derived, and the store fills them in so the UI never has to sum five numbers to
	// draw a progress ring. Total is deliberately the raw COUNT rather than the sum of
	// the five buckets: should a row ever carry a status outside the closed set, the
	// group's chips will visibly fail to add up instead of the row disappearing.
	Total  int `json:"total"`
	Active int `json:"active"`
}

func (c *QueueCounts) add(o QueueCounts) {
	c.Pending += o.Pending
	c.Processing += o.Processing
	c.Done += o.Done
	c.Failed += o.Failed
	c.Cancelled += o.Cancelled
	c.Total += o.Total
	c.Active += o.Active
}

// QueueSeasonGroup is one season of one show: the second level of the tree.
type QueueSeasonGroup struct {
	Season int         `json:"season"`
	Counts QueueCounts `json:"counts"`
	Newest time.Time   `json:"newest"` // most recent created_at in the season
}

// QueueShowGroup is one title: a show with its seasons nested, or a movie with none.
type QueueShowGroup struct {
	TMDBID    int         `json:"tmdb_id"`
	MediaType string      `json:"media_type"`
	Title     string      `json:"title"`
	PosterURL string      `json:"poster_url"`
	Counts    QueueCounts `json:"counts"` // rolled up across every season
	Newest    time.Time   `json:"newest"`
	// Seasons is empty for a movie and never nil, so the UI can iterate it blind.
	Seasons []QueueSeasonGroup `json:"seasons"`
}

// QueueGroups is the whole grouped view. Total and Active are Counts.Total and
// Counts.Active hoisted to the top level for the page's summary line.
type QueueGroups struct {
	Total  int              `json:"total"`
	Active int              `json:"active"`
	Counts QueueCounts      `json:"counts"`
	Shows  []QueueShowGroup `json:"shows"`
	Movies []QueueShowGroup `json:"movies"`
}

// ListQueueGroups summarises every queue row visible to the caller as one entry per
// movie and one per show, each show carrying its seasons. It is a single GROUP BY, so
// its cost tracks the number of distinct titles rather than the number of rows, and it
// makes ZERO TMDB calls: title and poster_url are already denormalised onto the queue
// rows themselves.
//
// PRIVACY — the one line in here that must not be got wrong. This reads the very same
// rows ListQueue does, and a queue row is a named person's viewing request: the list
// of titles someone asked for is exactly the sort of thing they did not publish. So
// the identical gate applies — ANONYMOUS (requester=="") sees nothing, a named user
// sees only their own rows, an admin sees everything — and the requester predicate
// goes INSIDE the aggregate. Filtering groups after the fact would be far too late:
// the counts would already be everyone's, and a count is enough to reveal that
// another user requested a title. A consequence worth knowing at the UI: a non-admin's
// "8 of 12 done" counts only their own requests for that show, exactly as their flat
// queue list only ever showed their own rows.
func (s *Store) ListQueueGroups(v Viewer) (*QueueGroups, error) {
	// Always a real object with real slices, even when the answer is "nothing" — the
	// handler marshals this straight through and the UI iterates both lists blind.
	groups := &QueueGroups{Shows: []QueueShowGroup{}, Movies: []QueueShowGroup{}}
	if !v.IsAdmin && v.Username == "" {
		return groups, nil
	}
	q := `SELECT tmdb_id, media_type, season,
                 MAX(title), MAX(poster_url), MAX(created_at), COUNT(*),
                 SUM(status='pending'), SUM(status='processing'),
                 SUM(status='done'), SUM(status='failed'), SUM(status='cancelled')
          FROM queue`
	// Both predicates go INSIDE the aggregate, for the same reason the requester one
	// always did: a COUNT computed over rows the viewer may not see and filtered
	// afterwards has already leaked: "3 pending" is enough to establish that a title
	// exists in a library the viewer was told nothing about.
	var (
		where []string
		args  []any
	)
	if !v.IsAdmin {
		where = append(where, `requested_by=?`)
		args = append(args, v.Username)
	}
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		where = append(where, scope)
		args = append(args, scopeArgs...)
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	// MAX(title) and MAX(poster_url) are not a heuristic. Both columns are DENORMALISED
	// copies of one TMDB lookup, written identically onto every row of a title, so any
	// row's value is the group's value and MAX simply picks one deterministically
	// without a correlated subquery. Where the copies do differ it is because an older
	// row predates the field being filled in, and MAX prefers a real string over '' —
	// which is the value we wanted anyway. (For a TV row, title holds the SHOW title,
	// not the episode title; every enqueue path writes it that way.)
	//
	// The GROUP BY term order matches idx_queue_group's leading columns, so SQLite walks
	// the index in group order and never sorts ROWS. The one temp b-tree that remains
	// sorts the finished GROUPS by recency — tens of them, not tens of thousands.
	q += ` GROUP BY tmdb_id, media_type, season
           ORDER BY MAX(created_at) DESC, tmdb_id, season`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type groupKey struct {
		mediaType string
		tmdbID    int
	}
	// The map holds an INDEX into the slice, not a pointer into it: append reallocates
	// the backing array and would leave every stored pointer writing into the old one.
	index := make(map[groupKey]int)
	for rows.Next() {
		var (
			tmdbID, season, total    int
			mediaType, title, poster string
			newestRaw                any
			c                        QueueCounts
		)
		if err := rows.Scan(&tmdbID, &mediaType, &season, &title, &poster, &newestRaw, &total,
			&c.Pending, &c.Processing, &c.Done, &c.Failed, &c.Cancelled); err != nil {
			return nil, err
		}
		c.Total, c.Active = total, c.Pending+c.Processing
		newest := sqliteTime(newestRaw)

		// Anything that is not a movie is treated as a show, so a media_type this code
		// has never heard of still surfaces in the tree rather than vanishing from it.
		dst := &groups.Shows
		if mediaType == "movie" {
			dst = &groups.Movies
		}
		key := groupKey{mediaType, tmdbID}
		i, ok := index[key]
		if !ok {
			*dst = append(*dst, QueueShowGroup{
				TMDBID: tmdbID, MediaType: mediaType, Title: title, PosterURL: poster,
				Seasons: []QueueSeasonGroup{},
			})
			i = len(*dst) - 1
			index[key] = i
		}
		g := &(*dst)[i]
		// A later season may carry the poster or title an earlier one was missing.
		if g.Title == "" {
			g.Title = title
		}
		if g.PosterURL == "" {
			g.PosterURL = poster
		}
		g.Counts.add(c)
		if newest.After(g.Newest) {
			g.Newest = newest
		}
		// A movie's season column is 0 on every row, so its one group already IS the
		// whole title and a nested season would just repeat it.
		if mediaType != "movie" {
			g.Seasons = append(g.Seasons, QueueSeasonGroup{Season: season, Counts: c, Newest: newest})
		}
		groups.Counts.add(c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Newest-first is right for the shows themselves — it is the order the flat queue
	// used — but wrong inside one: a show's seasons read 1, 2, 3.
	for i := range groups.Shows {
		seasons := groups.Shows[i].Seasons
		sort.Slice(seasons, func(a, b int) bool { return seasons[a].Season < seasons[b].Season })
	}
	groups.Total, groups.Active = groups.Counts.Total, groups.Counts.Active
	return groups, nil
}

// sqliteTime converts a timestamp read through an `any` into a time.Time. The grouped
// query has to scan MAX(created_at) that way rather than straight into a time.Time,
// because the driver types a result column from its DECLARED type: `created_at` is
// declared DATETIME and does arrive as a time.Time, but MAX(created_at) is an
// EXPRESSION, has no declared type, and arrives as the raw TEXT SQLite stores. A
// value that cannot be parsed comes back as the zero time, which sorts a group to the
// bottom of the tree but never drops it — the counts matter more than the ordering.
func sqliteTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case string:
		return parseSQLiteTimestamp(t)
	case []byte:
		return parseSQLiteTimestamp(string(t))
	}
	return time.Time{}
}

// sqliteTimeLayouts covers what actually lands in a DATETIME column here: CURRENT_TIMESTAMP
// writes "2006-01-02 15:04:05" in UTC, while a Go time.Time bound as a parameter is
// stored by the driver with an offset.
var sqliteTimeLayouts = []string{
	"2006-01-02 15:04:05",
	"2006-01-02 15:04:05.999999999-07:00",
	time.RFC3339Nano,
	"2006-01-02",
}

func parseSQLiteTimestamp(s string) time.Time {
	for _, layout := range sqliteTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t
		}
	}
	return time.Time{}
}

// CancelQueueItem cancels an in-flight (pending or processing) row. Returns the number of
// rows affected so the handler can distinguish "cancelled" from "not yours / already
// finished / gone" instead of reporting success on an unchanged row. A processing row is
// cancellable: the worker re-checks the status before it commits (see UpdateQueue).
//
// The library gate applies to the mutation as well as to the read, and the reason is the
// rows-affected count: it is a one-bit oracle. A row in a hidden library that answered
// "1 row cancelled" would confirm to the caller that the row is there, which is the same
// disclosure the read paths refuse to make. Gated, every such attempt returns 0 — the
// same answer as for a row that never existed.
func (s *Store) CancelQueueItem(id int64, v Viewer) (int64, error) {
	if v.IsAdmin {
		res, err := s.db.Exec(
			`UPDATE queue SET status='cancelled', stage=?, updated_at=CURRENT_TIMESTAMP WHERE id=? AND status IN ('pending','processing')`,
			StageCancelled, id)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if v.Username == "" {
		return 0, nil
	}
	scope, scopeArgs := v.libraryScope()
	args := append([]any{StageCancelled, id, v.Username}, scopeArgs...)
	res, err := s.db.Exec(
		`UPDATE queue SET status='cancelled', stage=?, updated_at=CURRENT_TIMESTAMP
			 WHERE id=? AND status IN ('pending','processing') AND requested_by=? AND `+scope, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteQueueItem removes a finished row. Returns rows affected (see CancelQueueItem).
// DeleteFinishedQueue removes every terminal (done|failed|cancelled) row the caller is
// allowed to remove, and reports how many went.
//
// The UI's "clear finished" used to delete row-by-row over whatever the flat feed had
// handed it — at most 100 rows — so against 1,245 finished items it cleared 8% per press
// and looked broken. Doing it in one statement also means one transaction rather than a
// hundred sequential round trips.
//
// The ownership rule matches DeleteQueueItem exactly: an admin clears everything, a
// signed-in user clears only their own, and an anonymous caller clears nothing. In-flight
// rows are never touched, so this cannot cancel work by accident.
func (s *Store) DeleteFinishedQueue(v Viewer) (int64, error) {
	if v.IsAdmin {
		res, err := s.db.Exec(`DELETE FROM queue WHERE status IN ('done','failed','cancelled')`)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if v.Username == "" {
		return 0, nil
	}
	// Library-gated like every other queue path, which here means a "clear finished"
	// leaves behind the caller's own terminal rows in libraries they can no longer see.
	// That is the correct trade: those rows are already invisible to them, so leaving
	// them costs nothing visible, while deleting them would make the reported count a
	// measure of how much is hidden.
	scope, scopeArgs := v.libraryScope()
	args := append([]any{v.Username}, scopeArgs...)
	res, err := s.db.Exec(
		`DELETE FROM queue WHERE requested_by=? AND status IN ('done','failed','cancelled')
		     AND `+scope, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) DeleteQueueItem(id int64, v Viewer) (int64, error) {
	if v.IsAdmin {
		res, err := s.db.Exec(`DELETE FROM queue WHERE id=?`, id)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if v.Username == "" {
		return 0, nil
	}
	scope, scopeArgs := v.libraryScope()
	args := append([]any{id, v.Username}, scopeArgs...)
	res, err := s.db.Exec(
		`DELETE FROM queue WHERE id=? AND requested_by=? AND status IN ('done','failed','cancelled')
		     AND `+scope, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) QueuePendingCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM queue WHERE status IN ('pending','processing')`).Scan(&n)
	return n, err
}

// ActiveQueueItem returns the newest in-flight (pending|processing) queue row for an
// identity AND requester, or nil if none. Used to make a repeat request idempotent — we
// hand back the existing row instead of enqueuing a duplicate that would show up
// alongside the library entry. Scoped by requester to match ListQueue's own filter.
func (s *Store) ActiveQueueItem(tmdbID int, mediaType string, season, episode int, requester string) (*QueueItem, error) {
	return s.ActiveQueueItemByIdentity(TMDBIdentity(tmdbID, mediaType, season, episode), requester)
}

// ActiveQueueItemByIdentity is ActiveQueueItem keyed on the full provider-qualified
// identity. The predicate here mirrors idx_queue_active_identity column for column,
// which is what makes "the row the index would have conflicted with" and "the row this
// returns" the same row — Enqueue depends on that to hand back the incumbent.
func (s *Store) ActiveQueueItemByIdentity(id Identity, requester string) (*QueueItem, error) {
	id = id.canonical()
	return scanQueueItem(s.db.QueryRow(
		`SELECT `+queueCols+` FROM queue
         WHERE provider=? AND provider_id=? AND media_type=? AND season=? AND episode=? AND requested_by=?
           AND status IN ('pending','processing')
         ORDER BY created_at DESC LIMIT 1`,
		id.Provider, id.ProviderID, id.MediaType, id.Season, id.Episode, requester))
}

// ClearTerminalQueue deletes finished (done|failed|cancelled) queue rows for an identity.
// Called when a fresh request supersedes them, so the queue never shows a stale "Failed"
// or duplicate "Completed" entry for a title the library has since resolved. In-flight rows
// (pending|processing) are left untouched.
func (s *Store) ClearTerminalQueue(tmdbID int, mediaType string, season, episode int) error {
	return s.ClearTerminalQueueByIdentity(TMDBIdentity(tmdbID, mediaType, season, episode))
}

// ClearTerminalQueueByIdentity is ClearTerminalQueue keyed on the full
// provider-qualified identity. This one is a DELETE, so getting the key wrong destroys
// data rather than merely failing to find it: keyed on tmdb_id alone, a fresh request
// for one catalogue's title 1622 would wipe another catalogue's finished rows for its
// unrelated title 1622 out of the user's history.
func (s *Store) ClearTerminalQueueByIdentity(id Identity) error {
	id = id.canonical()
	_, err := s.db.Exec(
		`DELETE FROM queue
         WHERE provider=? AND provider_id=? AND media_type=? AND season=? AND episode=?
           AND status IN ('done','failed','cancelled')`,
		id.Provider, id.ProviderID, id.MediaType, id.Season, id.Episode)
	return err
}

// ── Subscriptions ─────────────────────────────────────────────────────────────

const subCols = `id,tmdb_id,season,title,poster_url,library_name,requested_by,is_airing,last_checked,created_at`

func scanSubscription(sc scanner) (*Subscription, error) {
	var s Subscription
	var airing int
	var lastChecked sql.NullTime
	err := sc.Scan(&s.ID, &s.TMDBID, &s.Season, &s.Title, &s.PosterURL, &s.LibraryName,
		&s.RequestedBy, &airing, &lastChecked, &s.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Derived, not stored — the subscriptions table has no provider columns yet, and
	// UpsertSubscription refuses anything but TMDB, so this is the only value it can
	// legitimately have. Filling it in here keeps the JSON shape identical to Item and
	// QueueItem instead of leaving a field that is empty for no reason a client can see.
	s.SetTMDBIdentity(s.TMDBID)
	s.IsAiring = airing == 1
	if lastChecked.Valid {
		s.LastChecked = &lastChecked.Time
	}
	return &s, nil
}

// UpsertSubscription creates or refreshes an account's subscription to a season (idempotent
// per tmdb_id+season+requested_by). Following it again into another library moves it there;
// it never touches another account's subscription to the same season.
//
// It reconciles the identity like the other write paths, and then REFUSES anything that
// is not TMDB. That refusal is the honest thing to do rather than a limitation to
// apologise for: the table's uniqueness constraint is keyed on tmdb_id, so a
// non-TMDB subscription would be stored with tmdb_id 0 and would collide, season for
// season, with every other non-TMDB subscription — the exact silent collapse this whole
// change exists to prevent, just moved one table over. Widening it means rebuilding that
// constraint, which is a table rebuild rather than an additive column, so it is a
// separate change. Until then a caller finds out immediately instead of losing rows.
func (s *Store) UpsertSubscription(sub *Subscription) error {
	if err := reconcileIdentity(&sub.Provider, &sub.ProviderID, &sub.TMDBID); err != nil {
		return err
	}
	if sub.Provider != ProviderTMDB {
		return fmt.Errorf(
			"store: subscriptions are TMDB-only for now; provider %q cannot be subscribed to "+
				"(the table's UNIQUE constraint has no provider dimension yet)",
			sub.Provider)
	}
	_, err := s.db.Exec(`
	INSERT INTO subscriptions (tmdb_id, season, title, poster_url, library_name, requested_by, is_airing)
	VALUES (?, ?, ?, ?, ?, ?, 1)
	ON CONFLICT(tmdb_id, season, requested_by) DO UPDATE SET
		title=COALESCE(NULLIF(excluded.title,''), title),
		poster_url=COALESCE(NULLIF(excluded.poster_url,''), poster_url),
		library_name=COALESCE(NULLIF(excluded.library_name,''), library_name),
		is_airing=1`,
		sub.TMDBID, sub.Season, sub.Title, sub.PosterURL, sub.LibraryName, sub.RequestedBy)
	return err
}

// SubscriptionExists reports whether ANY account follows the season.
func (s *Store) SubscriptionExists(tmdbID, season int) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE tmdb_id=? AND season=?`, tmdbID, season).Scan(&n)
	return n > 0, err
}

// ListSubscriptions returns subscriptions visible to the caller. An anonymous Viewer
// sees nothing — a subscription names who requested it.
//
// It is library-gated too, and that also gates the release CALENDAR: GET /api/calendar
// builds its "your subscribed shows" section out of this exact call, so a show followed
// into a library the viewer can no longer see stops appearing there as well. That is the
// read path most easily missed, because the calendar looks like a TMDB feature rather
// than a library one.
func (s *Store) ListSubscriptions(v Viewer) ([]*Subscription, error) {
	if v.IsAdmin {
		return s.querySubs(`SELECT ` + subCols + ` FROM subscriptions ORDER BY created_at DESC`)
	}
	if v.Username == "" {
		return nil, nil
	}
	q := `SELECT ` + subCols + ` FROM subscriptions WHERE requested_by=?`
	args := []any{v.Username}
	if scope, scopeArgs := v.libraryScope(); scope != "" {
		q += ` AND ` + scope
		args = append(args, scopeArgs...)
	}
	return s.querySubs(q+` ORDER BY created_at DESC`, args...)
}

// ListAiringSubscriptions returns subscriptions still flagged as airing (for the checker task).
func (s *Store) ListAiringSubscriptions() ([]*Subscription, error) {
	return s.querySubs(`SELECT ` + subCols + ` FROM subscriptions WHERE is_airing=1 ORDER BY id`)
}

func (s *Store) querySubs(q string, args ...any) ([]*Subscription, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subs []*Subscription
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

func (s *Store) MarkSubscriptionChecked(id int64, isAiring bool) error {
	_, err := s.db.Exec(`UPDATE subscriptions SET last_checked=?, is_airing=? WHERE id=?`,
		time.Now(), boolToInt(isAiring), id)
	return err
}

// DeleteSubscription removes a subscription the caller owns (or any, for an admin).
// Returns rows affected so the handler can report "not yours" rather than success.
func (s *Store) DeleteSubscription(id int64, v Viewer) (int64, error) {
	if v.IsAdmin {
		res, err := s.db.Exec(`DELETE FROM subscriptions WHERE id=?`, id)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if v.Username == "" {
		return 0, nil
	}
	scope, scopeArgs := v.libraryScope()
	args := append([]any{id, v.Username}, scopeArgs...)
	res, err := s.db.Exec(`DELETE FROM subscriptions WHERE id=? AND requested_by=? AND `+scope, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
