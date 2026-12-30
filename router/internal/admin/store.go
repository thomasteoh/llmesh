package admin

import (
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
)

// readConns is how many reads may run at once. SQLite in WAL mode lets readers
// work beside each other and beside the one writer, so a long usage chart does
// not hold up request admission.
const readConns = 4

// reportConns is how many reports may run at once. They have connections of
// their own: a month of the request log takes seconds to read, and a few such
// pages open at once would otherwise leave none for request admission.
const reportConns = 2

// database is the state file opened three times: one connection that writes,
// and two small pools that can only read, of which Report uses the second. A read sees every write that has already
// returned.
//
// Exec and Begin are for changes to configuration and accounts, and drop
// every cached answer once the change is committed, so no write can forget to.
// execStat is for bookkeeping that nothing cached depends on.
type database struct {
	w, r, reports *sql.DB
	// changed runs after each committed change.
	changed func()
}

// openReadPool opens the read-only side of dbfile, which must exist already.
func openReadPool(dbfile string, conns int) (*sql.DB, error) {
	r, err := sql.Open("sqlite", dbfile+"?_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	r.SetMaxOpenConns(conns)
	r.SetMaxIdleConns(conns)
	return r, nil
}

func (d *database) Query(q string, args ...any) (*sql.Rows, error) { return d.r.Query(q, args...) }

// Report and ReportRow are Query and QueryRow for reads of usage, performance
// and the request log, which can be long.
func (d *database) Report(q string, args ...any) (*sql.Rows, error) {
	return d.reports.Query(q, args...)
}

func (d *database) ReportRow(q string, args ...any) *sql.Row { return d.reports.QueryRow(q, args...) }

func (d *database) QueryRow(q string, args ...any) *sql.Row { return d.r.QueryRow(q, args...) }

func (d *database) Exec(q string, args ...any) (sql.Result, error) {
	defer d.changed()
	return d.w.Exec(q, args...)
}

func (d *database) execStat(q string, args ...any) (sql.Result, error) { return d.w.Exec(q, args...) }

func (d *database) Begin() (*writeTx, error) {
	tx, err := d.w.Begin()
	if err != nil {
		return nil, err
	}
	return &writeTx{Tx: tx, changed: d.changed}, nil
}

// batchStat runs one statement for each set of arguments in a single
// transaction: all of them are stored, or none.
func (d *database) batchStat(q string, args [][]any) error {
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(q)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, a := range args {
		if _, err := stmt.Exec(a...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Close closes the writer last: SQLite then moves what is left in the -wal file
// into the state file, which can be copied on its own afterwards.
func (d *database) Close() error { return errors.Join(d.r.Close(), d.reports.Close(), d.w.Close()) }

// writeTx is a transaction whose commit drops cached answers.
type writeTx struct {
	*sql.Tx
	changed func()
}

func (t *writeTx) Commit() error {
	defer t.changed()
	return t.Tx.Commit()
}

// stateCache holds everything the request path and the scheduler read from the
// database, so that serving a request with a known key needs no query. Any
// change drops the whole cache and it refills on demand: changes are rare, and
// working out which entries one touches is not worth a stale permission.
//
// A reader takes the cache before it queries and stores into the one it took.
// If a change lands in between, that cache is already out of use, so an answer
// read before a change can never be served after it.
type stateCache struct {
	credentials sync.Map // API key hash → *credential
	subjects    sync.Map // owner → authz.Subject
	sharing     sync.Map // client token hash → *authz.Sharing (nil = shared default)

	aliases    atomic.Pointer[map[string][]types.AliasTarget]
	aliasNames atomic.Pointer[map[string][]string] // aliases without tiers
	aliasRules atomic.Pointer[map[string]aliasRules]
	opts       atomic.Pointer[types.RequestOptimization]
	modelAttrs atomic.Pointer[map[string]map[string]any]
	pricing    atomic.Pointer[map[string]ModelPricing]
	budgets    atomic.Pointer[map[string]Budget] // by subject; see budgets.go
}

// cached returns the cache in use.
func (s *State) cached() *stateCache {
	for {
		if c := s.cache.Load(); c != nil {
			return c
		}
		s.cache.CompareAndSwap(nil, &stateCache{})
	}
}

// invalidate drops every cached answer.
func (s *State) invalidate() { s.cache.Store(nil) }

// credential is what the router knows about one API key. Expiry is not
// settled here, since it passes without a write.
type credential struct {
	key    APIKey
	active bool // the owner exists and is not disabled
}

// credentialFor resolves an API key, or returns nil for one that is unknown or
// cannot be read. Unknown keys are not remembered, or guesses would fill memory.
func (s *State) credentialFor(key string) *credential {
	hash := HashSecret(key)
	c := s.cached()
	if v, ok := c.credentials.Load(hash); ok {
		return v.(*credential)
	}
	k, ok := s.LookupAPIKeyByHash(hash)
	if !ok {
		return nil
	}
	active, err := s.principalActive(ownerPrincipal(k.Owner))
	cred := &credential{key: k, active: active}
	if err == nil {
		c.credentials.Store(hash, cred)
	}
	return cred
}

// usable reports whether the key may make requests now.
func (c *credential) usable() bool {
	return c.active && (c.key.ExpiresAt.IsZero() || time.Now().Before(c.key.ExpiresAt))
}

// cachedSubject is keySubject for the request path and the scheduler. Callers
// must not modify what it returns.
func (s *State) cachedSubject(owner string) (authz.Subject, error) {
	c := s.cached()
	if v, ok := c.subjects.Load(owner); ok {
		return v.(authz.Subject), nil
	}
	subj, err := s.keySubject(owner)
	if err == nil {
		c.subjects.Store(owner, subj)
	}
	return subj, err
}
