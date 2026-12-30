package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
	_ "modernc.org/sqlite"
)

type User struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	// Role is the router-wide role a new account starts with ("admin" or
	// "member"), read by AddUser and the state.json import only. Roles live
	// in role bindings; this field is not loaded back and changing it does
	// nothing.
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	// CSRFToken is no longer checked: each session has its own (sessions table).
	// The column stays so that an older router can still open the database.
	CSRFToken string `json:"csrf_token,omitempty"`

	// Email is the address this user signs in with when email sign-in is
	// configured. It is only accepted as an identity once EmailVerified is set,
	// which happens when the user follows a verification link sent to it — so
	// claiming someone else's address gets you nothing.
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified,omitempty"`

	// GitHubUserID is GitHub's immutable numeric account id, the identity a
	// linked GitHub sign-in is matched on. GitHubLogin is the handle at link
	// time, kept only to display; a user who renames on GitHub stays linked.
	GitHubUserID string `json:"github_user_id,omitempty"`
	GitHubLogin  string `json:"github_login,omitempty"`

	// GoogleUserID is the OpenID Connect subject, Google's stable account id,
	// and GoogleEmail is the verified address at link time, kept only to
	// display. As with GitHub the match is on the id: a Google address can be
	// reassigned to another account, and matching on it would hand this one to
	// whoever inherits the mailbox.
	GoogleUserID string `json:"google_user_id,omitempty"`
	GoogleEmail  string `json:"google_email,omitempty"`

	// OIDCSubject is the account at the configured OpenID Connect provider,
	// stored as issuer#subject (see oidcSubjectID) because a subject is only
	// unique within its issuer. OIDCLabel is kept only to display.
	OIDCSubject string `json:"oidc_subject,omitempty"`
	OIDCLabel   string `json:"oidc_label,omitempty"`

	// ManagedBy names the identity provider that owns this account, or is
	// empty for an account managed here. A managed account was created by that
	// provider's sign-in, takes its role from the provider on every sign-in,
	// and can sign in no other way — otherwise a password or email link would
	// let someone the provider has since refused keep walking in.
	ManagedBy string `json:"managed_by,omitempty"`
}

// APIKey is a stored API key. The key material itself is never persisted:
// KeyHash is the SHA-256 of the key (the lookup identifier) and KeyPrefix is
// a short display prefix shown in the portal. The full key is only available
// at creation time.
type APIKey struct {
	Label         string
	Owner         string
	KeyHash       string // SHA-256 hex of the key
	KeyPrefix     string // display prefix, e.g. "sk-alice-1a2b…"
	Priority      string // "high" | "normal" | "low"
	MaxConcurrent int    // 0 = unlimited
	CreatedAt     time.Time
	// ExpiresAt, when set, is when the key stops working.
	ExpiresAt  time.Time
	LastUsedAt time.Time // zero until first use; updated at most once a minute
	CreatedBy  string    // who issued it, when not the owner
	// Scope narrows what the key may do below its owner's permissions.
	Scope KeyScope
}

// KeyScope restricts an API key. Empty fields restrict nothing. A scope can
// only narrow the owner's permissions: a model the owner may not use stays
// forbidden whatever the scope lists.
type KeyScope struct {
	// Models are globs over concrete model names ("qwen3-*").
	Models []string `json:"models,omitempty"`
	// Endpoints are request paths ("/v1/chat/completions").
	Endpoints []string `json:"endpoints,omitempty"`
}

// Empty reports whether the scope restricts nothing.
func (k KeyScope) Empty() bool { return len(k.Models) == 0 && len(k.Endpoints) == 0 }

// apiKeyColumns and scanAPIKey read a key the same way everywhere.
const apiKeyColumns = `key_hash, key_prefix, label, owner, priority, max_concurrent, created_at,
	expires_at, last_used_at, created_by, scope`

func scanAPIKey(sc rowScanner) (APIKey, error) {
	var k APIKey
	var created, expires, used, scope string
	if err := sc.Scan(&k.KeyHash, &k.KeyPrefix, &k.Label, &k.Owner, &k.Priority, &k.MaxConcurrent,
		&created, &expires, &used, &k.CreatedBy, &scope); err != nil {
		return APIKey{}, err
	}
	if scope != "" && json.Unmarshal([]byte(scope), &k.Scope) != nil {
		// Without its limits the key would reach everything its owner can, so
		// an unreadable scope expires it, as an unreadable expiry does.
		expires = "unreadable scope"
	}
	k.CreatedAt, _ = time.Parse(time.RFC3339, created)
	if expires != "" {
		var err error
		if k.ExpiresAt, err = time.Parse(time.RFC3339, expires); err != nil {
			// An unreadable expiry can only come from a bad write, and counts as
			// passed: that costs a reissued key, not a leak.
			k.ExpiresAt = time.Unix(0, 0)
		}
	}
	k.LastUsedAt, _ = time.Parse(time.RFC3339, used)
	return k, nil
}

// ClientToken is a stored worker token, hashed at rest like APIKey.
type ClientToken struct {
	Name        string
	Owner       string
	TokenHash   string // SHA-256 hex of the token
	TokenPrefix string // display prefix, e.g. "ct-alice-1a2b…"
	CreatedAt   time.Time
	LastUsedAt  time.Time // last connection; updated at most once a minute
	CreatedBy   string    // who issued it, when not the owner
}

// owner_slots is not read: reserved slots live in the sharing setting, and
// the column is kept only as migrateSharing's input from older databases.
const clientTokenColumns = `token_hash, token_prefix, name, owner, created_at, last_used_at, created_by`

func scanClientToken(sc rowScanner) (ClientToken, error) {
	var t ClientToken
	var created, used string
	if err := sc.Scan(&t.TokenHash, &t.TokenPrefix, &t.Name, &t.Owner, &created, &used, &t.CreatedBy); err != nil {
		return ClientToken{}, err
	}
	t.CreatedAt, _ = time.Parse(time.RFC3339, created)
	t.LastUsedAt, _ = time.Parse(time.RFC3339, used)
	return t, nil
}

// HashSecret returns the hex SHA-256 of an API key or client token, the form
// in which secrets are stored and looked up. The inputs are 128-bit random
// values, so a fast unsalted hash is appropriate (unlike passwords).
func HashSecret(s string) string { return hashToken(s) }

// SecretPrefix returns a short display prefix for a generated secret. Keys and
// tokens end in 32 random hex chars; keep the type/owner part plus 4 chars so
// entries remain recognisable without exposing usable key material.
func SecretPrefix(s string) string {
	if len(s) > 32 {
		return s[:len(s)-28] + "…"
	}
	if len(s) > 8 {
		return s[:8] + "…"
	}
	return "****"
}

// legacyAPIKey / legacyClientToken mirror the plaintext shapes found in old
// state.json files; used only for first-startup import.
type legacyAPIKey struct {
	Label         string    `json:"label"`
	Owner         string    `json:"owner"`
	Key           string    `json:"key"`
	Priority      string    `json:"priority"`
	MaxConcurrent int       `json:"max_concurrent,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

type legacyClientToken struct {
	Name       string         `json:"name"`
	Owner      string         `json:"owner"`
	Token      string         `json:"token"`
	CreatedAt  time.Time      `json:"created_at"`
	OwnerSlots map[string]int `json:"owner_slots,omitempty"`
}

// stateData is kept only for migrating legacy state.json files on first startup.
type stateData struct {
	Users        []User              `json:"users"`
	APIKeys      []legacyAPIKey      `json:"api_keys"`
	ClientTokens []legacyClientToken `json:"client_tokens"`
	ModelAliases map[string][]string `json:"model_aliases,omitempty"`
}

// UnmarshalJSON handles migration from the old map[string]string format.
func (sd *stateData) UnmarshalJSON(data []byte) error {
	var raw struct {
		Users        []User              `json:"users"`
		APIKeys      []legacyAPIKey      `json:"api_keys"`
		ClientTokens []legacyClientToken `json:"client_tokens"`
		ModelAliases json.RawMessage     `json:"model_aliases,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	sd.Users = raw.Users
	sd.APIKeys = raw.APIKeys
	sd.ClientTokens = raw.ClientTokens
	if len(raw.ModelAliases) > 0 {
		var newFmt map[string][]string
		if err := json.Unmarshal(raw.ModelAliases, &newFmt); err == nil {
			sd.ModelAliases = newFmt
			return nil
		}
		var oldFmt map[string]string
		if err := json.Unmarshal(raw.ModelAliases, &oldFmt); err == nil {
			sd.ModelAliases = make(map[string][]string, len(oldFmt))
			for alias, model := range oldFmt {
				sd.ModelAliases[alias] = []string{model}
			}
		}
	}
	return nil
}

// State is the mutable runtime state, persisted to a SQLite database.
type State struct {
	db *database

	// cache holds what the request path reads; see store.go.
	cache atomic.Pointer[stateCache]

	// authzEngine is the compiled access model; see access_store.go.
	authzEngine atomic.Pointer[authz.Engine]
	reloadMu    sync.Mutex // see ReloadAuthz
	adminMu     sync.Mutex // see keepAnAdmin
	// denials keeps recent refused accesses for the Policies tab.
	denials denialLog
	// onAudit, if set, is told of each audit entry. Set before serving.
	onAudit func(AuditEntry)

	// lastTouch throttles last_used_at writes for keys and tokens to one per
	// credential per minute, so recording use does not turn every inference
	// request into a database write.
	lastTouch sync.Map

	// ledger counts recent usage for checking budgets; see budgets.go.
	ledger *ledger
	// now is the clock usage and budgets go by; tests replace it.
	now func() time.Time
}

// dbPath converts a .json path to a .db path so that tests using .json paths
// transparently get a SQLite file instead.
func dbPath(path string) string {
	if strings.HasSuffix(path, ".json") {
		return strings.TrimSuffix(path, ".json") + ".db"
	}
	return path
}

// restrictDBFile makes sure other users of the machine cannot read the
// database, which holds the OAuth and SMTP secrets. A new file is private to
// the owner; an existing one keeps its group access, since a backup may use
// it. SQLite gives the -wal and -shm files the mode of the database.
func restrictDBFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o007 != 0 {
			// Not the owner, or a filesystem without modes: nothing to do.
			_ = os.Chmod(p, fi.Mode().Perm()&^0o007)
		}
	}
	return nil
}

// Close closes the state file. Nothing may use the state afterwards.
func (s *State) Close() error { return s.db.Close() }

// LoadState opens (or creates) the SQLite database at path.
// If path ends in .json it is converted to .db.
// On first open, if a legacy state.json exists at the original path, its data is imported.
func LoadState(path string) (*State, error) {
	dbfile := dbPath(path)
	if err := restrictDBFile(dbfile); err != nil {
		return nil, fmt.Errorf("open state db: %w", err)
	}
	// This is the writing connection; reads get their own pool below.
	//
	// busy_timeout makes a writer wait for the lock instead of failing instantly
	// with SQLITE_BUSY. SetMaxOpenConns(1) below already serialises this process's
	// own writes, so this only matters when something else holds a handle on the
	// same file — a second State in-process, or another router pointed at it. The
	// pragma is applied per connection at open time, so it survives pool recycling.
	db, err := sql.Open("sqlite", dbfile+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open state db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("set WAL mode: %w", err)
	}
	if err := createSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateSecretColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate secrets to hashed storage: %w", err)
	}
	// After migrateSecretColumns, which rebuilds api_keys and client_tokens
	// on old databases and would drop columns added before it.
	if err := createAccessSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	reads, err := openReadPool(dbfile, readConns)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open state db for reading: %w", err)
	}
	reports, err := openReadPool(dbfile, reportConns)
	if err != nil {
		db.Close()
		reads.Close()
		return nil, fmt.Errorf("open state db for reports: %w", err)
	}
	s := &State{now: time.Now}
	s.db = &database{w: db, r: reads, reports: reports, changed: s.invalidate}
	if err := s.maybeMigrateJSON(path, dbfile); err != nil {
		s.db.Close()
		return nil, err
	}
	if err := s.migrateAccess(); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("migrate access model: %w", err)
	}
	if err := s.pruneRetiredActions(); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("prune retired permissions: %w", err)
	}
	// Fail closed: a router that cannot compile its access policies must not
	// start and serve without them.
	if err := s.ReloadAuthz(); err != nil {
		s.db.Close()
		return nil, err
	}
	if err := s.migrateSharing(); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("migrate capacity sharing: %w", err)
	}
	if err := s.loadLedger(); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("read recent usage: %w", err)
	}
	return s, nil
}

func createSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			username          TEXT PRIMARY KEY,
			password_hash     TEXT NOT NULL DEFAULT '',
			role              TEXT NOT NULL DEFAULT 'member',
			disabled          INTEGER NOT NULL DEFAULT 0,
			csrf_token        TEXT NOT NULL DEFAULT '',
			send_isolation    INTEGER NOT NULL DEFAULT 0,
			receive_isolation INTEGER NOT NULL DEFAULT 0,
			email             TEXT NOT NULL DEFAULT '',
			email_verified    INTEGER NOT NULL DEFAULT 0,
			github_user_id    TEXT NOT NULL DEFAULT '',
			github_login      TEXT NOT NULL DEFAULT '',
			google_user_id    TEXT NOT NULL DEFAULT '',
			google_email      TEXT NOT NULL DEFAULT '',
			oidc_subject      TEXT NOT NULL DEFAULT '',
			oidc_label        TEXT NOT NULL DEFAULT '',
			managed_by        TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE IF NOT EXISTS api_keys (
			key_hash       TEXT PRIMARY KEY,
			key_prefix     TEXT NOT NULL DEFAULT '',
			label          TEXT NOT NULL DEFAULT '',
			owner          TEXT NOT NULL DEFAULT '',
			priority       TEXT NOT NULL DEFAULT 'normal',
			max_concurrent INTEGER NOT NULL DEFAULT 0,
			created_at     TEXT NOT NULL DEFAULT '',
			UNIQUE(owner, label)
		);
		CREATE TABLE IF NOT EXISTS client_tokens (
			token_hash   TEXT PRIMARY KEY,
			token_prefix TEXT NOT NULL DEFAULT '',
			name         TEXT NOT NULL DEFAULT '',
			owner        TEXT NOT NULL DEFAULT '',
			created_at   TEXT NOT NULL DEFAULT '',
			owner_slots  TEXT NOT NULL DEFAULT '{}',
			UNIQUE(owner, name)
		);
		CREATE TABLE IF NOT EXISTS model_aliases (
			alias    TEXT NOT NULL,
			model    TEXT NOT NULL,
			priority INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (alias, model)
		);
		CREATE TABLE IF NOT EXISTS settings (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE IF NOT EXISTS model_pricing (
			model      TEXT PRIMARY KEY,
			input_ppm  INTEGER NOT NULL DEFAULT 0,
			output_ppm INTEGER NOT NULL DEFAULT 0,
			cached_ppm INTEGER, -- NULL: cached prompt tokens cost the input rate
			basis      TEXT NOT NULL DEFAULT 'estimated',
			updated_at TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE IF NOT EXISTS usage_hourly (
			bucket            TEXT NOT NULL,
			owner             TEXT NOT NULL DEFAULT '',
			key_label         TEXT NOT NULL DEFAULT '',
			model             TEXT NOT NULL DEFAULT '',
			requests          INTEGER NOT NULL DEFAULT 0,
			prompt_tokens     INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			cached_prompt_tokens INTEGER NOT NULL DEFAULT 0, -- part of prompt_tokens
			PRIMARY KEY (bucket, owner, key_label, model)
		);
		CREATE INDEX IF NOT EXISTS idx_usage_hourly_owner ON usage_hourly(owner, bucket);
		CREATE TABLE IF NOT EXISTS perf_hourly (
			bucket          TEXT NOT NULL,
			owner           TEXT NOT NULL DEFAULT '',
			key_label       TEXT NOT NULL DEFAULT '',
			model           TEXT NOT NULL DEFAULT '',
			client          TEXT NOT NULL DEFAULT '',
			samples         INTEGER NOT NULL DEFAULT 0,
			queue_ms_sum    REAL NOT NULL DEFAULT 0,
			queue_ms_max    REAL NOT NULL DEFAULT 0,
			total_ms_sum    REAL NOT NULL DEFAULT 0,
			total_ms_max    REAL NOT NULL DEFAULT 0,
			ttft_samples    INTEGER NOT NULL DEFAULT 0,
			ttft_ms_sum     REAL NOT NULL DEFAULT 0,
			ttft_ms_max     REAL NOT NULL DEFAULT 0,
			prefill_samples INTEGER NOT NULL DEFAULT 0,
			prefill_ms_sum  REAL NOT NULL DEFAULT 0,
			prefill_tokens  INTEGER NOT NULL DEFAULT 0,
			decode_samples  INTEGER NOT NULL DEFAULT 0,
			decode_ms_sum   REAL NOT NULL DEFAULT 0,
			decode_tokens   INTEGER NOT NULL DEFAULT 0,
			backend_samples INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (bucket, owner, key_label, model, client)
		);
		CREATE INDEX IF NOT EXISTS idx_perf_hourly_owner ON perf_hourly(owner, bucket);
		CREATE INDEX IF NOT EXISTS idx_perf_hourly_client ON perf_hourly(client, bucket);
		CREATE TABLE IF NOT EXISTS audit_log (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			at        TEXT NOT NULL,
			actor     TEXT NOT NULL DEFAULT '',
			action    TEXT NOT NULL DEFAULT '',
			target    TEXT NOT NULL DEFAULT '',
			ip        TEXT NOT NULL DEFAULT ''
		);
	`)
	if err != nil {
		return err
	}
	dropUpstreamRouters(db)
	// Alias preference tiers. Defaulting to 0 puts every pre-existing target in
	// the same tier, which is exactly the load-spreading behaviour they had
	// before preference existed — upgrading changes no routing decision.
	_, _ = db.Exec(`ALTER TABLE model_aliases ADD COLUMN priority INTEGER NOT NULL DEFAULT 0`)
	// Prompt-cache accounting. Usage recorded before it counts as uncached, and
	// a rate without a cached price charges every prompt token the same, so
	// upgrading moves no figure.
	_, _ = db.Exec(`ALTER TABLE usage_hourly ADD COLUMN cached_prompt_tokens INTEGER NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE model_pricing ADD COLUMN cached_ppm INTEGER`)
	// Prompt tokens reused per client. Rows from before count neither, so they
	// do not dilute the share.
	_, _ = db.Exec(`ALTER TABLE perf_hourly ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE perf_hourly ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0`)
	// Per-user request-isolation flags, read once by migrateSharing, which
	// turns them into policies; nothing reads them after that.
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN send_isolation INTEGER NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN receive_isolation INTEGER NOT NULL DEFAULT 0`)
	// Non-destructive migration: federated sign-in identities. Both default
	// empty, so an existing database keeps password-only sign-in until someone
	// links an identity.
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN email TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN email_verified INTEGER NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN github_user_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN github_login TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN google_user_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN google_email TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN oidc_subject TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN oidc_label TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE users ADD COLUMN managed_by TEXT NOT NULL DEFAULT ''`)
	// An identity must resolve to exactly one account, so the database — not
	// just the handler that happens to write it — refuses a second claim on the
	// same GitHub account or the same verified address. Unverified duplicates
	// are allowed and simply never become sign-in identities. Both indexes are
	// created after the ALTERs above so an upgraded database has the columns.
	if _, err := db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_github_user_id
		 ON users(github_user_id) WHERE github_user_id <> ''`,
	); err != nil {
		return err
	}
	if _, err := db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_google_user_id
		 ON users(google_user_id) WHERE google_user_id <> ''`,
	); err != nil {
		return err
	}
	if _, err := db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_oidc_subject
		 ON users(oidc_subject) WHERE oidc_subject <> ''`,
	); err != nil {
		return err
	}
	if _, err := db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_verified_email
		 ON users(email) WHERE email <> '' AND email_verified = 1`,
	); err != nil {
		return err
	}
	return nil
}

// tableHasColumn reports whether the named table has the named column.
func tableHasColumn(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, table, column string) bool {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil && name == column {
			return true
		}
	}
	return false
}

// migrateSecretColumns rewrites databases that still store plaintext API keys
// or client tokens (schema versions before hashing-at-rest) into the hashed
// shape. Each secret is replaced by its SHA-256 plus a display prefix; the
// plaintext is not retained anywhere.
func migrateSecretColumns(db *sql.DB) error {
	if tableHasColumn(db, "api_keys", "key") {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		rows, err := tx.Query(`SELECT key, label, owner, priority, max_concurrent, created_at FROM api_keys`)
		if err != nil {
			return err
		}
		type oldKey struct {
			key, label, owner, priority, createdAt string
			maxConcurrent                          int
		}
		var olds []oldKey
		for rows.Next() {
			var o oldKey
			if err := rows.Scan(&o.key, &o.label, &o.owner, &o.priority, &o.maxConcurrent, &o.createdAt); err != nil {
				rows.Close()
				return err
			}
			olds = append(olds, o)
		}
		rows.Close()
		if _, err := tx.Exec(`
			DROP TABLE api_keys;
			CREATE TABLE api_keys (
				key_hash       TEXT PRIMARY KEY,
				key_prefix     TEXT NOT NULL DEFAULT '',
				label          TEXT NOT NULL DEFAULT '',
				owner          TEXT NOT NULL DEFAULT '',
				priority       TEXT NOT NULL DEFAULT 'normal',
				max_concurrent INTEGER NOT NULL DEFAULT 0,
				created_at     TEXT NOT NULL DEFAULT '',
				UNIQUE(owner, label)
			);
		`); err != nil {
			return err
		}
		for _, o := range olds {
			if _, err := tx.Exec(
				`INSERT INTO api_keys (key_hash, key_prefix, label, owner, priority, max_concurrent, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				HashSecret(o.key), SecretPrefix(o.key), o.label, o.owner, o.priority, o.maxConcurrent, o.createdAt,
			); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if tableHasColumn(db, "client_tokens", "token") {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		rows, err := tx.Query(`SELECT token, name, owner, created_at, owner_slots FROM client_tokens`)
		if err != nil {
			return err
		}
		type oldTok struct {
			token, name, owner, createdAt, ownerSlots string
		}
		var olds []oldTok
		for rows.Next() {
			var o oldTok
			if err := rows.Scan(&o.token, &o.name, &o.owner, &o.createdAt, &o.ownerSlots); err != nil {
				rows.Close()
				return err
			}
			olds = append(olds, o)
		}
		rows.Close()
		if _, err := tx.Exec(`
			DROP TABLE client_tokens;
			CREATE TABLE client_tokens (
				token_hash   TEXT PRIMARY KEY,
				token_prefix TEXT NOT NULL DEFAULT '',
				name         TEXT NOT NULL DEFAULT '',
				owner        TEXT NOT NULL DEFAULT '',
				created_at   TEXT NOT NULL DEFAULT '',
				owner_slots  TEXT NOT NULL DEFAULT '{}',
				UNIQUE(owner, name)
			);
		`); err != nil {
			return err
		}
		for _, o := range olds {
			if _, err := tx.Exec(
				`INSERT INTO client_tokens (token_hash, token_prefix, name, owner, created_at, owner_slots) VALUES (?, ?, ?, ?, ?, ?)`,
				HashSecret(o.token), SecretPrefix(o.token), o.name, o.owner, o.createdAt, o.ownerSlots,
			); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// AuditEntry is a single entry in the persistent audit log.
type AuditEntry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Target string    `json:"target"`
	IP     string    `json:"ip"`
}

// RecordAudit appends an entry to the audit log. Errors are silently dropped
// since audit logging must never break the action that triggered it.
func (s *State) RecordAudit(actor, action, target, ip string) {
	now := time.Now().UTC()
	_, _ = s.db.execStat(
		`INSERT INTO audit_log (at, actor, action, target, ip) VALUES (?, ?, ?, ?, ?)`,
		now.Format(time.RFC3339), actor, action, target, ip,
	)
	if s.onAudit != nil {
		s.onAudit(AuditEntry{At: now, Actor: actor, Action: action, Target: target, IP: ip})
	}
}

// auditRetention is how long audit entries are kept.
const auditRetention = 365 * 24 * time.Hour

// PruneAuditBefore deletes audit entries older than cutoff.
func (s *State) PruneAuditBefore(cutoff time.Time) error {
	_, err := s.db.Exec(`DELETE FROM audit_log WHERE at < ?`, cutoff.UTC().Format(time.RFC3339))
	return err
}

// GetAuditLog returns up to limit entries from the audit log, newest first.
func (s *State) GetAuditLog(limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.Query(
		`SELECT id, at, actor, action, target, ip FROM audit_log ORDER BY id DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var atStr string
		if err := rows.Scan(&e.ID, &atStr, &e.Actor, &e.Action, &e.Target, &e.IP); err != nil {
			continue
		}
		e.At, _ = time.Parse(time.RFC3339, atStr)
		out = append(out, e)
	}
	return out, rows.Err()
}

// maybeMigrateJSON imports data from a legacy state.json if the DB has no users yet.
func (s *State) maybeMigrateJSON(jsonPath, dbfile string) error {
	// When called with a .db path directly, look for a peer .json file to migrate from.
	candidateJSON := jsonPath
	if jsonPath == dbfile {
		candidateJSON = strings.TrimSuffix(dbfile, ".db") + ".json"
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	data, err := os.ReadFile(candidateJSON)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// A file that is there but cannot be read must stop startup: carrying on
	// would look like a new install and offer setup to the first visitor.
	if err != nil {
		return fmt.Errorf("read legacy state: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	var sd stateData
	if err := json.Unmarshal(data, &sd); err != nil {
		return fmt.Errorf("parse legacy state: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, u := range sd.Users {
		disabled := boolInt(u.Disabled)
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO users (username, password_hash, role, disabled, csrf_token) VALUES (?, ?, ?, ?, ?)`,
			u.Username, u.PasswordHash, u.Role, disabled, u.CSRFToken,
		); err != nil {
			return err
		}
	}
	for _, k := range sd.APIKeys {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO api_keys (key_hash, key_prefix, label, owner, priority, max_concurrent, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			HashSecret(k.Key), SecretPrefix(k.Key), k.Label, k.Owner, k.Priority, k.MaxConcurrent, k.CreatedAt.Format(time.RFC3339),
		); err != nil {
			return err
		}
	}
	for _, t := range sd.ClientTokens {
		slots := marshalOwnerSlots(t.OwnerSlots)
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO client_tokens (token_hash, token_prefix, name, owner, created_at, owner_slots) VALUES (?, ?, ?, ?, ?, ?)`,
			HashSecret(t.Token), SecretPrefix(t.Token), t.Name, t.Owner, t.CreatedAt.Format(time.RFC3339), slots,
		); err != nil {
			return err
		}
	}
	for alias, models := range sd.ModelAliases {
		for _, model := range models {
			if _, err := tx.Exec(
				`INSERT OR IGNORE INTO model_aliases (alias, model) VALUES (?, ?)`,
				alias, model,
			); err != nil {
				return err
			}
		}
	}
	// If the router ran before the file was put there, the conversions that
	// give these accounts their roles were done with nobody to convert.
	if _, err := tx.Exec(`DELETE FROM settings WHERE key IN (?, ?)`, authzMigratedKey, sharingMigratedKey); err != nil {
		return err
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func marshalOwnerSlots(m map[string]int) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// --- Setup ---

func (s *State) NeedsSetup() bool {
	var count int
	s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count)
	return count == 0
}

// --- Users ---

// userColumns is the column list every user read selects, in the order
// scanUser expects. Keeping the two together means adding a column touches one
// pair of definitions rather than each of the three queries that read a user.
const userColumns = `username, password_hash, disabled, csrf_token,
	email, email_verified,
	github_user_id, github_login, google_user_id, google_email,
	oidc_subject, oidc_label, managed_by`

// rowScanner is satisfied by both *sql.Row and *sql.Rows.
type rowScanner interface{ Scan(dest ...any) error }

func scanUser(sc rowScanner) (User, error) {
	var u User
	var disabled, emailVerified int
	err := sc.Scan(&u.Username, &u.PasswordHash, &disabled, &u.CSRFToken,
		&u.Email, &emailVerified,
		&u.GitHubUserID, &u.GitHubLogin, &u.GoogleUserID, &u.GoogleEmail,
		&u.OIDCSubject, &u.OIDCLabel, &u.ManagedBy)
	if err != nil {
		return User{}, err
	}
	u.Disabled = disabled != 0
	u.EmailVerified = emailVerified != 0
	return u, nil
}

func (s *State) LookupUser(username string) (User, bool) {
	u, err := lookupUser(s.db, username)
	return u, err == nil
}

// errNotFound tells an account that does not exist from one that could not be
// read.
var errNotFound = errors.New("not found")

// lookupUser reads one user from the database or within a transaction.
func lookupUser(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, username string) (User, error) {
	u, err := scanUser(q.QueryRow(
		`SELECT `+userColumns+` FROM users WHERE username = ?`, username))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return User{}, fmt.Errorf("user %w: %s", errNotFound, username)
	case err != nil:
		return User{}, fmt.Errorf("read user %s: %w", username, err)
	}
	return u, nil
}

// oauthIDColumns maps a provider key to the column holding its account id. It
// is the only place a provider name becomes SQL, so a key that is not one of
// these can never reach a query.
var oauthIDColumns = map[string]string{
	"github": "github_user_id",
	"google": "google_user_id",
	"oidc":   "oidc_subject",
}

// LookupUserByOAuth returns the account linked to a provider account id. An
// empty id never matches, so an unlinked account cannot be reached by one, and
// an unknown provider matches nothing at all.
func (s *State) LookupUserByOAuth(provider, id string) (User, bool) {
	column, known := oauthIDColumns[provider]
	if !known || id == "" {
		return User{}, false
	}
	u, err := scanUser(s.db.QueryRow(
		`SELECT `+userColumns+` FROM users WHERE `+column+` = ?`, id))
	if err != nil {
		return User{}, false
	}
	return u, true
}

// LookupUserByVerifiedEmail returns the account that has proved control of an
// address. Unverified claims are invisible here, which is what stops one user
// from receiving another's sign-in links by typing their address.
func (s *State) LookupUserByVerifiedEmail(email string) (User, bool) {
	email = NormalizeEmail(email)
	if email == "" {
		return User{}, false
	}
	u, err := scanUser(s.db.QueryRow(
		`SELECT `+userColumns+` FROM users WHERE email = ? AND email_verified = 1`, email))
	if err != nil {
		return User{}, false
	}
	return u, true
}

func (s *State) AddUser(u User) error {
	if err := ValidUsername(u.Username); err != nil {
		return err
	}
	if where, err := s.accessLeftFor(u.Username); err != nil {
		return err
	} else if where != "" {
		return fmt.Errorf("username %q belonged to a deleted account that %s still names, and a new account would inherit its access; remove it there first or choose another name", u.Username, where)
	}
	_, err := s.db.Exec(
		`INSERT INTO users (username, password_hash, role, disabled, csrf_token) VALUES (?, ?, ?, ?, ?)`,
		u.Username, u.PasswordHash, u.Role, boolInt(u.Disabled), u.CSRFToken,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("username %q already exists", u.Username)
		}
		return err
	}
	s.ledger.forget(u.Username)
	return s.bindInitialRole(u.Username, u.Role)
}

// ProvisionOIDCUser creates an account for an OIDC identity seen for the first
// time, already linked to it and marked as managed by the provider.
//
// The insert carries the identity, so the unique index on oidc_subject settles
// a race between two first sign-ins by the same person: the loser gets the
// winner's account rather than a second one. A taken username gets a numeric
// suffix, since the name is derived from the provider and two people there can
// share one.
func (s *State) ProvisionOIDCUser(base, role string, ident oauthIdentity) (User, error) {
	token, err := generateCSRFToken()
	if err != nil {
		return User{}, err
	}
	for i := 1; i <= 100; i++ {
		username := base
		if i > 1 {
			username = fmt.Sprintf("%s-%d", base, i)
		}
		if _, taken := s.LookupUser(username); !taken {
			if where, err := s.accessLeftFor(username); err != nil {
				return User{}, err
			} else if where != "" {
				continue // it would inherit a deleted account's access
			}
		}
		_, err := s.db.Exec(
			`INSERT INTO users (username, role, csrf_token, oidc_subject, oidc_label, managed_by)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			username, role, token, ident.ID, ident.Label, providerOIDC,
		)
		if err == nil {
			s.ledger.forget(username)
			if err := s.bindInitialRole(username, role); err != nil {
				return User{}, err
			}
			u, _ := s.LookupUser(username)
			return u, nil
		}
		msg := err.Error()
		if strings.Contains(msg, "users.oidc_subject") {
			if u, ok := s.LookupUserByOAuth(providerOIDC, ident.ID); ok {
				return u, nil
			}
			return User{}, err
		}
		if !strings.Contains(msg, "users.username") {
			return User{}, err
		}
	}
	return User{}, fmt.Errorf("no free username derived from %q", base)
}

// AddFirstAdmin atomically creates the initial admin account, but only if no
// users exist yet. This closes the first-run race where two concurrent setup
// requests both pass NeedsSetup() and each create an admin.
func (s *State) AddFirstAdmin(u User) error {
	if err := ValidUsername(u.Username); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("setup has already been completed")
	}
	if _, err := tx.Exec(
		`INSERT INTO users (username, password_hash, role, disabled, csrf_token) VALUES (?, ?, ?, ?, ?)`,
		u.Username, u.PasswordHash, u.Role, boolInt(u.Disabled), u.CSRFToken,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO role_bindings (principal, role, team) VALUES (?, ?, '')`,
		userPrincipal(u.Username), authz.RoleOwner); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.bumpAuthz()
}

// UpdateUser reads a user, applies fn, and writes the result in one
// transaction, so concurrent updates to different fields all survive. fn runs
// while the database is held and must not use State.
func (s *State) UpdateUser(username string, fn func(*User)) error {
	return s.updateUser(username, nil, fn)
}

// updateUser is UpdateUser, also recording what disabled the account when
// disabledBy is not nil.
func (s *State) updateUser(username string, disabledBy *string, fn func(*User)) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u, err := lookupUser(tx, username)
	if err != nil {
		return err
	}
	before := u
	fn(&u)
	u.Email = NormalizeEmail(u.Email)
	if u.Email == "" {
		// Verification describes an address; with none claimed there is nothing
		// to have verified, so the flag cannot outlive the address it refers to.
		u.EmailVerified = false
	}
	_, err = tx.Exec(
		`UPDATE users SET password_hash = ?, disabled = ?, csrf_token = ?,
		 email = ?, email_verified = ?,
		 github_user_id = ?, github_login = ?, google_user_id = ?, google_email = ?,
		 oidc_subject = ?, oidc_label = ?, managed_by = ?
		 WHERE username = ?`,
		u.PasswordHash, boolInt(u.Disabled), u.CSRFToken,
		u.Email, boolInt(u.EmailVerified),
		u.GitHubUserID, u.GitHubLogin, u.GoogleUserID, u.GoogleEmail,
		u.OIDCSubject, u.OIDCLabel, u.ManagedBy, username,
	)
	if err != nil {
		return identityConflictError(err)
	}
	// Re-enabling clears whatever disabled the account.
	if !u.Disabled && before.Disabled && disabledBy == nil {
		disabledBy = new(string)
	}
	if disabledBy != nil {
		if _, err := tx.Exec(`UPDATE users SET disabled_by = ? WHERE username = ?`, *disabledBy, username); err != nil {
			return err
		}
	}
	// A disabled account is already refused on every request; ending its
	// sessions as well means re-enabling it later does not revive them.
	if u.Disabled && !before.Disabled {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE username = ?`, username); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// identityConflictError turns the unique-index violation raised by a second
// claim on a GitHub account or verified address into something the portal can
// show a user, since "constraint failed: ..." explains nothing to them.
func identityConflictError(err error) error {
	// SQLite names the offending column rather than the partial index, so the
	// match is on the column.
	msg := err.Error()
	switch {
	case strings.Contains(msg, "users.github_user_id"):
		return fmt.Errorf("that GitHub account is already linked to another user")
	case strings.Contains(msg, "users.google_user_id"):
		return fmt.Errorf("that Google account is already linked to another user")
	case strings.Contains(msg, "users.oidc_subject"):
		return fmt.Errorf("that single sign-on account is already linked to another user")
	case strings.Contains(msg, "users.email"):
		return fmt.Errorf("that email address is already in use by another user")
	}
	return err
}

func (s *State) Users() []User {
	rows, err := s.db.Query(`SELECT ` + userColumns + ` FROM users ORDER BY username`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		if u, err := scanUser(rows); err == nil {
			out = append(out, u)
		}
	}
	return out
}

// DeleteUser permanently removes a disabled user and the credentials they own.
// Deletion is restricted to disabled users so an active account cannot be
// removed out from under a live session; the account must be disabled first.
// The user's API keys and client tokens are deleted in the same transaction,
// otherwise those secrets would keep authenticating after the owner is gone.
// Historical usage rows and audit records are intentionally retained; a new
// account of the same name does not see them (history_start.go).
func (s *State) DeleteUser(actor, target string) error {
	if actor == target {
		return fmt.Errorf("cannot delete yourself")
	}
	u, ok := s.LookupUser(target)
	if !ok {
		return fmt.Errorf("user not found: %s", target)
	}
	if !u.Disabled {
		return fmt.Errorf("only disabled users can be deleted; disable %q first", target)
	}
	defer s.keepAnAdmin()()
	if s.isPrivileged(target) && s.otherActivePrivileged(target) == 0 {
		return fmt.Errorf("cannot delete the last admin account")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM api_keys WHERE owner = ?`, target); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM client_tokens WHERE owner = ?`, target); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM team_members WHERE username = ?`,
		`DELETE FROM role_bindings WHERE principal = 'user:' || ?`,
		`DELETE FROM sessions WHERE username = ?`,
	} {
		if _, err := tx.Exec(q, target); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`DELETE FROM users WHERE username = ?`, target)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("user not found: %s", target)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Their isolation policies would otherwise outlive them.
	if err := s.syncIsolationPolicies(target, false, false); err != nil {
		return err
	}
	return s.bumpAuthz()
}

// --- API Keys ---

// LookupAPIKey finds a key record by the plaintext key presented by a caller.
func (s *State) LookupAPIKey(key string) (APIKey, bool) {
	return s.LookupAPIKeyByHash(HashSecret(key))
}

// LookupAPIKeyByHash finds a key record by its stored hash — the identifier
// the portal uses in forms, since the plaintext is never available again.
func (s *State) LookupAPIKeyByHash(hash string) (APIKey, bool) {
	k, err := scanAPIKey(s.db.QueryRow(`SELECT `+apiKeyColumns+` FROM api_keys WHERE key_hash = ?`, hash))
	if err != nil {
		return APIKey{}, false
	}
	return k, true
}

func (s *State) APIKeysFor(owner string, isAdmin bool) []APIKey {
	var (
		rows *sql.Rows
		err  error
	)
	if isAdmin {
		rows, err = s.db.Query(`SELECT ` + apiKeyColumns + ` FROM api_keys ORDER BY owner, label`)
	} else {
		rows, err = s.db.Query(`SELECT `+apiKeyColumns+` FROM api_keys WHERE owner = ? ORDER BY label`, owner)
	}
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		if k, err := scanAPIKey(rows); err == nil {
			out = append(out, k)
		}
	}
	return out
}

func (s *State) AddAPIKey(k APIKey) error {
	_, err := s.db.Exec(
		`INSERT INTO api_keys (key_hash, key_prefix, label, owner, priority, max_concurrent, created_at, expires_at, created_by, scope)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.KeyHash, k.KeyPrefix, k.Label, k.Owner, k.Priority, k.MaxConcurrent, k.CreatedAt.Format(time.RFC3339),
		timeString(k.ExpiresAt), k.CreatedBy, scopeString(k.Scope),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return inField("label", fmt.Errorf("label %q already exists for this user", k.Label))
		}
		return err
	}
	return nil
}

// UpdateAPIKeyPriority updates a key identified by its hash.
func (s *State) UpdateAPIKeyPriority(keyHash, priority string) error {
	switch priority {
	case "high", "normal", "low":
	default:
		return fmt.Errorf("invalid priority %q", priority)
	}
	res, err := s.db.Exec(`UPDATE api_keys SET priority = ? WHERE key_hash = ?`, priority, keyHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("key not found")
	}
	return nil
}

// UpdateAPIKeyMaxConcurrent updates a key identified by its hash.
func (s *State) UpdateAPIKeyMaxConcurrent(keyHash string, limit int) error {
	if limit < 0 {
		return fmt.Errorf("max_concurrent must be >= 0")
	}
	res, err := s.db.Exec(`UPDATE api_keys SET max_concurrent = ? WHERE key_hash = ?`, limit, keyHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("key not found")
	}
	return nil
}

func (s *State) MaxConcurrentFor(key string) int {
	c := s.credentialFor(key)
	if c == nil {
		return 0
	}
	return c.key.MaxConcurrent
}

// RevokeAPIKey deletes a key identified by its hash.
func (s *State) RevokeAPIKey(owner, keyHash string, isAdmin bool) error {
	var (
		res sql.Result
		err error
	)
	if isAdmin {
		res, err = s.db.Exec(`DELETE FROM api_keys WHERE key_hash = ?`, keyHash)
	} else {
		res, err = s.db.Exec(`DELETE FROM api_keys WHERE key_hash = ? AND owner = ?`, keyHash, owner)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("key not found")
	}
	return nil
}

func (s *State) APIKeyCount() int {
	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM api_keys`).Scan(&count)
	return count
}

// ValidAPIKey reports whether a key may be used to make requests. A key whose
// owner is disabled is refused: disabling a user is how an admin cuts off
// access, and a key that outlived it would leave the user able to spend the
// router's capacity with nothing in the portal showing why. A key with no
// owning user row (a legacy key from before accounts existed) is unaffected.
//
// Every check goes through principalActive, the same liveness test sessions
// and client tokens use, and a key past its expiry is refused.
func (s *State) ValidAPIKey(key string) bool {
	c := s.credentialFor(key)
	if c == nil || !c.usable() {
		return false
	}
	s.touch("api_keys", "key_hash", c.key.KeyHash)
	return true
}

// KeyHash is what identifies key where the key itself should not be kept.
func (s *State) KeyHash(key string) string { return HashSecret(key) }

// KeyWithdrawn reports whether a key that was accepted no longer would be: it
// was revoked or has expired, or its owner is gone or disabled. False when that
// can't be read, since the key was good when its request came in.
func (s *State) KeyWithdrawn(hash string) bool {
	if v, ok := s.cached().credentials.Load(hash); ok {
		return !v.(*credential).usable()
	}
	k, err := scanAPIKey(s.db.QueryRow(`SELECT `+apiKeyColumns+` FROM api_keys WHERE key_hash = ?`, hash))
	if err != nil {
		return errors.Is(err, sql.ErrNoRows)
	}
	active, err := s.principalActive(ownerPrincipal(k.Owner))
	return err == nil && !(&credential{key: k, active: active}).usable()
}

// expired reports whether an RFC 3339 expiry has passed. Empty means never.
func expired(at string) bool {
	if at == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, at)
	// An unreadable expiry is treated as passed: it can only come from a bad
	// write, and failing closed costs a reissued key, not a leak.
	return err != nil || !time.Now().Before(t)
}

// touch records that a credential was used, at most once a minute per
// credential.
func (s *State) touch(table, column, hash string) {
	now := time.Now()
	k := table + "\x00" + hash
	if prev, ok := s.lastTouch.Load(k); ok && now.Sub(prev.(time.Time)) < time.Minute {
		return
	}
	s.lastTouch.Store(k, now)
	_, _ = s.db.execStat(`UPDATE `+table+` SET last_used_at = ? WHERE `+column+` = ?`, now.UTC().Format(time.RFC3339), hash)
}

func (s *State) PriorityFor(key string) types.Priority {
	c := s.credentialFor(key)
	if c == nil {
		return types.PriorityNormal
	}
	return types.PriorityFromString(c.key.Priority)
}

func (s *State) OwnerFor(key string) string {
	c := s.credentialFor(key)
	if c == nil {
		return ""
	}
	return c.key.Owner
}

func (s *State) LabelFor(key string) string {
	c := s.credentialFor(key)
	if c == nil {
		return ""
	}
	return c.key.Owner + "/" + c.key.Label
}

// --- Clients ---

// LookupClientToken finds a token record by the plaintext token presented by
// a connecting client.
func (s *State) LookupClientToken(token string) (ClientToken, bool) {
	return s.LookupClientTokenByHash(HashSecret(token))
}

// LookupActiveClientToken is LookupClientToken for authenticating a client
// connection: a token whose owner is disabled is refused, for the same reason
// ValidAPIKey refuses their keys. The portal's own lookups go through
// LookupClientToken, so an admin can still see and manage a disabled user's
// tokens.
func (s *State) LookupActiveClientToken(token string) (ClientToken, bool) {
	ct, ok := s.LookupClientToken(token)
	if !ok {
		return ClientToken{}, false
	}
	if !s.PrincipalActive(ownerPrincipal(ct.Owner)) {
		return ClientToken{}, false
	}
	s.touch("client_tokens", "token_hash", ct.TokenHash)
	return ct, true
}

// ClientTokenActive reports whether the token with this hash exists and its
// owner may still act.
func (s *State) ClientTokenActive(hash string) bool {
	ct, ok := s.LookupClientTokenByHash(hash)
	return ok && s.PrincipalActive(ownerPrincipal(ct.Owner))
}

// LookupClientTokenByHash finds a token record by its stored hash — the
// identifier used by portal forms and by the hub's connection registry.
func (s *State) LookupClientTokenByHash(hash string) (ClientToken, bool) {
	t, err := scanClientToken(s.db.QueryRow(`SELECT `+clientTokenColumns+` FROM client_tokens WHERE token_hash = ?`, hash))
	if err != nil {
		return ClientToken{}, false
	}
	return t, true
}

func (s *State) ClientTokensFor(owner string, isAdmin bool) []ClientToken {
	var (
		rows *sql.Rows
		err  error
	)
	if isAdmin {
		rows, err = s.db.Query(`SELECT ` + clientTokenColumns + ` FROM client_tokens ORDER BY owner, name`)
	} else {
		rows, err = s.db.Query(`SELECT `+clientTokenColumns+` FROM client_tokens WHERE owner = ? ORDER BY name`, owner)
	}
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ClientToken
	for rows.Next() {
		if t, err := scanClientToken(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func (s *State) AddClientToken(t ClientToken) error {
	_, err := s.db.Exec(
		`INSERT INTO client_tokens (token_hash, token_prefix, name, owner, created_at, created_by) VALUES (?, ?, ?, ?, ?, ?)`,
		t.TokenHash, t.TokenPrefix, t.Name, t.Owner, t.CreatedAt.Format(time.RFC3339), t.CreatedBy,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return inField("name", fmt.Errorf("name %q already exists for this user", t.Name))
		}
		return err
	}
	return nil
}

// RevokeClientToken deletes a token identified by its hash.
func (s *State) RevokeClientToken(owner, tokenHash string, isAdmin bool) error {
	var (
		res sql.Result
		err error
	)
	if isAdmin {
		res, err = s.db.Exec(`DELETE FROM client_tokens WHERE token_hash = ?`, tokenHash)
	} else {
		res, err = s.db.Exec(`DELETE FROM client_tokens WHERE token_hash = ? AND owner = ?`, tokenHash, owner)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("token not found")
	}
	return nil
}

// SetClientReservedSlots sets how many of a client's slots are held back
// for its owner side on one model ("*" for every model not listed); 0 removes
// the reservation. The rest of the sharing setting is kept.
func (s *State) SetClientReservedSlots(tokenHash, model string, slots int) error {
	if model == "any" {
		model = "*"
	}
	sh, err := s.editableSharing(tokenHash)
	if err != nil {
		return err
	}
	if sh.ReservedSlots == nil {
		sh.ReservedSlots = map[string]int{}
	}
	if slots > 0 {
		sh.ReservedSlots[model] = slots
	} else {
		delete(sh.ReservedSlots, model)
	}
	return s.SetClientSharing(tokenHash, sh)
}

// reservedFromOwnerSlots converts pre-v2 owner slots to reserved slots:
// "any" (which reserved slots for "any" requests) becomes "*", every model's
// default, which can only hold back more.
func reservedFromOwnerSlots(slots map[string]int) map[string]int {
	out := map[string]int{}
	for m, n := range slots {
		if n <= 0 {
			continue
		}
		if m == "any" {
			m = "*"
		}
		out[m] = n
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *State) ClientTokenCount() int {
	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM client_tokens`).Scan(&count)
	return count
}

// dropUpstreamRouters removes the table of upstream routers, from when a
// router could join another as a client. Federation was removed once access
// management could share capacity inside one router; the table held each
// upstream's client token in plaintext, so it goes rather than lingering.
// The URLs are logged so an admin knows which tokens to revoke upstream.
func dropUpstreamRouters(db *sql.DB) {
	rows, err := db.Query(`SELECT url FROM upstream_routers`)
	if err != nil {
		return // no table: a new database, or already dropped
	}
	var urls []string
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil {
			urls = append(urls, u)
		}
	}
	rows.Close()
	if len(urls) > 0 {
		slog.Warn("admin: upstream routers are no longer supported; their configuration was removed. Revoke their client tokens on the upstream routers.",
			"urls", strings.Join(urls, ", "))
	}
	_, _ = db.Exec(`DROP TABLE upstream_routers`)
}

func genRandom(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func GenAPIKeyValue(owner string) (string, error) {
	r, err := genRandom(16)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sk-%s-%s", owner, r), nil
}

func GenClientTokenValue(owner string) (string, error) {
	r, err := genRandom(16)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ct-%s-%s", owner, r), nil
}

// --- CSRF Token helpers ---

func generateCSRFToken() (string, error) {
	return genRandom(32)
}

func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// --- Model Aliases ---

// AliasTargets returns the alias→ranked targets map, each target list ordered
// most-preferred first (by priority, then model name for a stable order within a
// tier). The result is a cached, immutable snapshot shared across callers;
// callers must not mutate it. The cache is rebuilt lazily after any alias
// mutation invalidates it.
func (s *State) AliasTargets() map[string][]types.AliasTarget {
	c := s.cached()
	if cached := c.aliases.Load(); cached != nil {
		return *cached
	}
	rows, err := s.db.Query(`SELECT alias, model, priority FROM model_aliases ORDER BY alias, priority, model`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[string][]types.AliasTarget)
	for rows.Next() {
		var alias string
		var t types.AliasTarget
		if err := rows.Scan(&alias, &t.Model, &t.Priority); err == nil {
			out[alias] = append(out[alias], t)
		}
	}
	if rows.Err() == nil {
		c.aliases.Store(&out)
	}
	return out
}

// AliasMap returns the alias→models map with tiers stripped, preserving the
// preferred-first ordering of AliasTargets. For callers that only need to know
// which models an alias reaches. Cached and immutable; callers must not mutate it.
func (s *State) AliasMap() map[string][]string {
	c := s.cached()
	if cached := c.aliasNames.Load(); cached != nil {
		return *cached
	}
	targets := s.AliasTargets()
	out := make(map[string][]string, len(targets))
	for alias, ts := range targets {
		models := make([]string, 0, len(ts))
		for _, t := range ts {
			models = append(models, t.Model)
		}
		out[alias] = models
	}
	c.aliasNames.Store(&out)
	return out
}

// AddAlias adds a target to an alias in the most-preferred tier (0), matching
// the pre-preference behaviour where every target of an alias was interchangeable.
func (s *State) AddAlias(alias, model string) error {
	return s.AddAliasWithPriority(alias, model, 0)
}

// AddAliasWithPriority adds a target to an alias at an explicit preference tier.
// Lower is preferred; targets sharing a tier are load-spread rather than ordered.
func (s *State) AddAliasWithPriority(alias, model string, priority int) error {
	if alias == "" || model == "" {
		return fmt.Errorf("alias and model must not be blank")
	}
	if priority < 0 {
		return fmt.Errorf("priority must not be negative")
	}
	_, err := s.db.Exec(`INSERT INTO model_aliases (alias, model, priority) VALUES (?, ?, ?)`, alias, model, priority)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("alias %q → %q already exists", alias, model)
		}
		return err
	}
	return nil
}

// MoveAliasTarget shifts one target of an alias by delta places in its preference
// order (-1 promotes, +1 demotes) and renumbers the whole group to a strict
// 0..n-1 sequence. Renumbering is what makes the arrows predictable: a group with
// tied tiers has no unambiguous "one place up", so the first move resolves the
// group into an explicit chain. Moving past either end is a no-op.
func (s *State) MoveAliasTarget(alias, model string, delta int) error {
	targets := s.AliasTargets()[alias]
	if len(targets) == 0 {
		return fmt.Errorf("alias %q not found", alias)
	}
	idx := -1
	for i, t := range targets {
		if t.Model == model {
			idx = i
			break
		}
	}
	if idx == -1 {
		return fmt.Errorf("alias %q → %q not found", alias, model)
	}
	dest := idx + delta
	if dest < 0 || dest >= len(targets) {
		return nil
	}
	// Copy before reordering: the snapshot from AliasTargets is shared.
	order := make([]string, len(targets))
	for i, t := range targets {
		order[i] = t.Model
	}
	order[idx], order[dest] = order[dest], order[idx]

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, m := range order {
		if _, err := tx.Exec(`UPDATE model_aliases SET priority = ? WHERE alias = ? AND model = ?`, i, alias, m); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

func (s *State) DeleteAlias(alias, model string) error {
	res, err := s.db.Exec(`DELETE FROM model_aliases WHERE alias = ? AND model = ?`, alias, model)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("alias %q → %q not found", alias, model)
	}
	return nil
}

func (s *State) DeleteAliasGroup(alias string) error {
	res, err := s.db.Exec(`DELETE FROM model_aliases WHERE alias = ?`, alias)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("alias %q not found", alias)
	}
	return nil
}

// --- Request optimization settings ---

// optKeys maps each settings-table key to a pointer accessor on a
// RequestOptimization struct. It is the single source of truth for which
// toggles exist, used by both the reader and the validating writer.
var optKeys = map[string]func(*types.RequestOptimization) *bool{
	"reqopt.coalesce":           func(o *types.RequestOptimization) *bool { return &o.Coalesce },
	"reqopt.coalesce_normalize": func(o *types.RequestOptimization) *bool { return &o.CoalesceNormalize },
	"reqopt.prefix_affinity":    func(o *types.RequestOptimization) *bool { return &o.PrefixAffinity },
	"reqopt.prefix_wait":        func(o *types.RequestOptimization) *bool { return &o.PrefixWait },
	"reqopt.clear_old_results":  func(o *types.RequestOptimization) *bool { return &o.ClearOldResults },
	"reqopt.dedup_results":      func(o *types.RequestOptimization) *bool { return &o.DedupResults },
	"reqopt.compact_json":       func(o *types.RequestOptimization) *bool { return &o.CompactJSON },
	"reqopt.response_cache":     func(o *types.RequestOptimization) *bool { return &o.ResponseCache },
	"reqopt.clean_requests":     func(o *types.RequestOptimization) *bool { return &o.CleanRequests },
	"reqopt.clean_aggressive":   func(o *types.RequestOptimization) *bool { return &o.CleanAggressive },
	"reqopt.clamp_params":       func(o *types.RequestOptimization) *bool { return &o.ClampParams },
}

// RequestOpts returns the request-optimization toggles. The result is a cached
// snapshot rebuilt lazily after any settings mutation; safe to call on the hot path.
func (s *State) RequestOpts() types.RequestOptimization {
	c := s.cached()
	if cached := c.opts.Load(); cached != nil {
		return *cached
	}
	o := types.DefaultRequestOptimization()
	rows, err := s.db.Query(`SELECT key, value FROM settings WHERE key LIKE 'reqopt.%'`)
	if err != nil {
		return o
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			continue
		}
		if accessor, ok := optKeys[key]; ok {
			*accessor(&o) = value == "1"
		}
		if t, ok := optNumbers[key]; ok {
			if n, err := strconv.Atoi(value); err == nil && n >= t.Min && n <= t.Max {
				*t.field(&o.OptimizationTuning) = n
			}
		}
		if key == dropSystemLinesKey {
			o.DropSystemLines = strings.Split(value, "\n")
		}
	}
	if rows.Err() == nil {
		c.opts.Store(&o)
	}
	return o
}

// SetRequestOpt persists a single request-optimization toggle. The key must be
// one of the known reqopt.* keys.
func (s *State) SetRequestOpt(key string, enabled bool) error {
	if _, ok := optKeys[key]; !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	val := "0"
	if enabled {
		val = "1"
	}
	if _, err := s.db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, val,
	); err != nil {
		return err
	}
	return nil
}

// optNumber is one tuning setting: where it goes, what it is called in an error
// message, and the values it may take.
type optNumber struct {
	field    func(*types.OptimizationTuning) *int
	Name     string
	Min, Max int
}

var optNumbers = map[string]optNumber{
	"reqopt.warm_head_start_seconds": {func(t *types.OptimizationTuning) *int { return &t.WarmHeadStartSeconds }, "queue head start", 0, 600},
	"reqopt.job_cost_tokens":         {func(t *types.OptimizationTuning) *int { return &t.JobCostTokens }, "weight of a running job", 0, 1000000},
	"reqopt.max_wait_seconds":        {func(t *types.OptimizationTuning) *int { return &t.MaxWaitSeconds }, "longest wait", 1, 300},
	"reqopt.clear_at_percent":        {func(t *types.OptimizationTuning) *int { return &t.ClearAtPercent }, "share of the context window", 20, 95},
	"reqopt.keep_results":            {func(t *types.OptimizationTuning) *int { return &t.KeepResults }, "number of results to keep", 1, 100},
	"reqopt.min_repeat_chars":        {func(t *types.OptimizationTuning) *int { return &t.MinRepeatChars }, "shortest repeat", 200, 1000000},
	"reqopt.response_cache_minutes":  {func(t *types.OptimizationTuning) *int { return &t.ResponseCacheMinutes }, "time to keep answers", 1, 1440},
	"reqopt.response_cache_mb":       {func(t *types.OptimizationTuning) *int { return &t.ResponseCacheMB }, "memory for answers", 1, 4096},
}

// SetRequestOptNumbers stores tuning settings given as text, all or none. An
// empty value goes back to the default.
func (s *State) SetRequestOptNumbers(values map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, v := range values {
		t, ok := optNumbers[key]
		if !ok {
			return fmt.Errorf("unknown setting %q", key)
		}
		if v = strings.TrimSpace(v); v == "" {
			if _, err := tx.Exec(`DELETE FROM settings WHERE key = ?`, key); err != nil {
				return err
			}
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < t.Min || n > t.Max {
			return inField(key, fmt.Errorf("%s must be a whole number from %d to %d", t.Name, t.Min, t.Max))
		}
		if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, strconv.Itoa(n)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const dropSystemLinesKey = "reqopt.drop_system_lines"

// SetDropSystemLines stores the beginnings of system prompt lines to remove,
// one to a line of text. Blank ones are skipped; none at all removes nothing.
func (s *State) SetDropSystemLines(text string) error {
	var keep []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if len(l) < 4 || len(l) > 200 {
			return fmt.Errorf("%q: a line beginning must be 4 to 200 characters", l)
		}
		keep = append(keep, l)
	}
	if len(keep) > 20 {
		return fmt.Errorf("at most 20 line beginnings can be listed")
	}
	if len(keep) == 0 {
		_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, dropSystemLinesKey)
		return err
	}
	_, err := s.db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		dropSystemLinesKey, strings.Join(keep, "\n"))
	return err
}

// portalHostKey is the settings-table key holding the admin-set public host that
// overrides the configured/auto-detected value in the portal.
const portalHostKey = "portal.host"

// PortalHost returns the admin-configured public host override, or "" when none
// is set (in which case the caller falls back to config/auto-detection).
func (s *State) PortalHost() string {
	var v string
	s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, portalHostKey).Scan(&v)
	return v
}

// SetPortalHost stores the public host override. An empty host clears the
// override so the portal reverts to the configured or auto-detected value.
func (s *State) SetPortalHost(host string) error {
	if host == "" {
		_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, portalHostKey)
		return err
	}
	_, err := s.db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		portalHostKey, host,
	)
	return err
}

// timeString formats a time for storage, with the zero time as empty.
func timeString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func scopeString(k KeyScope) string {
	if k.Empty() {
		return ""
	}
	b, _ := json.Marshal(k)
	return string(b)
}
