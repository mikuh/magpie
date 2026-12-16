// Package billing maintains prepaid balances for organizations. Its database
// is independent of usage logs, provider costs and personal gateway keys.
package billing

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/yetone/magpie/internal/appdir"
	_ "github.com/yetone/magpie/internal/sqlitedb"
)

var (
	ErrInvalid  = errors.New("invalid billing value")
	ErrConflict = errors.New("conflicting billing change")
	ErrNotFound = errors.New("billing record not found")
	ErrDenied   = errors.New("invalid or disabled organization key")
	ErrFunds    = errors.New("insufficient organization balance")
	ErrUnpriced = errors.New("no active price for this model")
)

const (
	defaultCurrency = "CNY"
	legacyCurrency  = "USD"
)

// All monetary columns are integer millionths of the ledger currency. STRICT rejects
// sums SQLite would otherwise silently promote to floating point on overflow.
// Totals and ledger changes commit together. The request path never scans
// history, even when checking a retried credit or settlement.
const schema = `
CREATE TABLE orgs (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL UNIQUE COLLATE NOCASE,
	factor INTEGER NOT NULL CHECK(factor > 0),
	off INTEGER NOT NULL DEFAULT 0,
	credited INTEGER NOT NULL DEFAULT 0 CHECK(credited >= 0),
	held INTEGER NOT NULL DEFAULT 0 CHECK(held >= 0),
	spent INTEGER NOT NULL DEFAULT 0 CHECK(spent >= 0)
) STRICT;
CREATE TABLE keys (
	id TEXT PRIMARY KEY,
	org_id TEXT NOT NULL REFERENCES orgs,
	name TEXT NOT NULL,
	digest BLOB UNIQUE NOT NULL,
	masked TEXT NOT NULL,
	off INTEGER NOT NULL DEFAULT 0,
	input INTEGER NOT NULL DEFAULT 0,
	output INTEGER NOT NULL DEFAULT 0,
	calls INTEGER NOT NULL DEFAULT 0,
	spent INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX keys_by_org ON keys(org_id);
CREATE TABLE prices (
	model TEXT PRIMARY KEY,
	input INTEGER NOT NULL CHECK(input > 0),
	output INTEGER NOT NULL CHECK(output > 0),
	factor INTEGER NOT NULL CHECK(factor > 0),
	off INTEGER NOT NULL
) STRICT;
CREATE TABLE ledger (
	seq INTEGER PRIMARY KEY,
	id TEXT UNIQUE NOT NULL,
	at INTEGER NOT NULL,
	org_id TEXT NOT NULL REFERENCES orgs,
	key_id TEXT REFERENCES keys,
	kind TEXT NOT NULL CHECK(kind IN ('credit','hold','charge','released')),
	amount INTEGER NOT NULL CHECK(amount >= 0),
	request_id TEXT UNIQUE,
	note TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	input INTEGER NOT NULL DEFAULT 0,
	output INTEGER NOT NULL DEFAULT 0,
	input_rate INTEGER,
	output_rate INTEGER,
	model_factor INTEGER,
	org_factor INTEGER
) STRICT;
CREATE INDEX pending ON ledger(at) WHERE kind='hold';
CREATE INDEX posted ON ledger(at) WHERE kind IN ('credit','charge');
CREATE INDEX history ON ledger(org_id,at) WHERE kind IN ('credit','charge');
`

// The first release stored dollars without a currency marker. A new file
// must be rejected by that release, otherwise it would display yuan as USD.
const cnySchema = `
CREATE TABLE ledger_currency (
	id INTEGER PRIMARY KEY CHECK(id=1),
	code TEXT NOT NULL CHECK(code='CNY')
) STRICT;
INSERT INTO ledger_currency(id,code) VALUES(1,'CNY');
PRAGMA user_version=2;
`

func randomID(prefix string, n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

type mode int

const (
	read mode = iota
	write
	create
	migrate
)

// SQLite admits one writer at a time. Queue this process's writers before
// opening files so a burst does not cause dozens of busy-handler retries.
// Readers do not take this lock.
var writer sync.Mutex

func transact(m mode, fn func(*sql.Tx) error) error {
	return withLedger(m, func(tx *sql.Tx, _ string) error { return fn(tx) })
}

// Check the denomination sent by the administrator inside the same
// transaction as the amount, even on a replay of a credit.
func inCurrency(m mode, currency string, fn func(*sql.Tx) error) error {
	if currency != defaultCurrency && currency != legacyCurrency {
		return ErrInvalid
	}
	// An old form can edit a USD file but must never create one, or
	// leave an uninitialized file behind when there is no ledger yet.
	existing := m == create && currency == legacyCurrency
	if existing {
		m = write
	}
	err := withLedger(m, func(tx *sql.Tx, current string) error {
		if currency != current {
			return ErrConflict
		}
		return fn(tx)
	})
	if existing && errors.Is(err, ErrNotFound) {
		return ErrConflict
	}
	return err
}

// withLedger confines each operation to the database it opened. Writers take
// the SQLite write lock before checking the available funds or key state,
// including across a gateway and a separately running administration process.
func withLedger(m mode, fn func(*sql.Tx, string) error) error {
	if usePostgres() {
		return postgresLedger(m, fn)
	}
	return sqliteLedger(m, fn)
}

func sqliteLedger(m mode, fn func(*sql.Tx, string) error) error {
	dir := appdir.Config()
	path := filepath.Join(dir, "billing.db")
	if m != read {
		writer.Lock()
		defer writer.Unlock()
	}
	if m == create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	} else if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	p := filepath.ToSlash(path)
	if len(p) >= 2 && p[1] == ':' {
		p = "/" + p
	}
	query := "mode=rw&_pragma=busy_timeout(10000)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)"
	if m != read {
		query += "&_txlock=immediate"
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: query}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	var currency string
	switch {
	case version == 0 && m == create:
		if _, err := tx.Exec(schema + cnySchema + aliasSchema + rateSchema); err != nil {
			return err
		}
		currency = defaultCurrency
	case version == 1:
		currency = legacyCurrency
	case version == 2:
		if err := tx.QueryRow("SELECT code FROM ledger_currency WHERE id=1").Scan(&currency); err != nil || currency != defaultCurrency {
			return errors.New("invalid billing currency")
		}
	default:
		return errors.New("unknown billing database version")
	}
	if err := fn(tx, currency); err != nil {
		return err
	}
	return tx.Commit()
}

func updateOne(tx *sql.Tx, statement string, args ...any) error {
	res, err := tx.Exec(statement, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}
