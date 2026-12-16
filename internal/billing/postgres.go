package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const postgresEnv = "MAGPIE_BILLING_DATABASE_URL"

//go:embed postgres.sql
var postgresSchema string

// Tests use a fresh, randomly named schema in a disposable database.
var pgNamespace = "magpie_billing"

var errPostgres = errors.New("billing PostgreSQL unavailable: check database access and schema")

func usePostgres() bool {
	_, direct := os.LookupEnv(postgresEnv)
	_, file := os.LookupEnv(postgresEnv + "_FILE")
	return direct || file
}

// Never echo a URL, a driver parse error (may include a password), or
// SQL details containing key digests or customer data to the client/log.
func postgresURL() (string, error) {
	raw, direct := os.LookupEnv(postgresEnv)
	path, file := os.LookupEnv(postgresEnv + "_FILE")
	if direct == file {
		return "", errors.New("set exactly one billing PostgreSQL URL or URL file")
	}
	if file {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", errors.New("cannot read billing PostgreSQL URL file")
		}
		raw = strings.TrimSpace(string(b))
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") || len(u.Path) <= 1 || u.Fragment != "" {
		return "", errors.New("invalid billing PostgreSQL URL")
	}
	return raw, nil
}

type pgStore struct {
	id    [32]byte
	db    *sql.DB
	ready atomic.Bool
	init  sync.Mutex
}

var pgCache struct {
	sync.Mutex
	store *pgStore
}

// One bounded pool per process. A changed secret gets a new pool. Old
// in-flight transactions can finish, but no request falls back to SQLite.
func postgresPool() (*pgStore, error) {
	raw, err := postgresURL()
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256([]byte(pgNamespace + "\x00" + raw))
	pgCache.Lock()
	old := pgCache.store
	if old != nil && old.id == id {
		pgCache.Unlock()
		return old, nil
	}
	pgCache.Unlock()
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, errors.New("invalid billing PostgreSQL settings")
	}
	cfg.ConnectTimeout = 5 * time.Second
	cfg.RuntimeParams["search_path"] = pgx.Identifier{pgNamespace}.Sanitize() + ",pg_catalog,pg_temp"
	cfg.RuntimeParams["lock_timeout"] = "8s"
	cfg.RuntimeParams["statement_timeout"] = "15s"
	cfg.RuntimeParams["synchronous_commit"] = "on"
	cfg.RuntimeParams["application_name"] = "magpie-billing"
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	db.SetConnMaxLifetime(30 * time.Minute)
	pgCache.Lock()
	old = pgCache.store
	if old != nil && old.id == id {
		pgCache.Unlock()
		db.Close()
		return old, nil
	}
	s := &pgStore{id: id, db: db}
	pgCache.store = s
	pgCache.Unlock()
	if old != nil {
		old.db.Close()
	}
	return s, nil
}

// A transaction-scoped advisory lock serializes first use across gateways.
// Existing ledgers only receive the additive price and token columns.
func (s *pgStore) initialize(ctx context.Context) error {
	if s.ready.Load() {
		return nil
	}
	s.init.Lock()
	defer s.init.Unlock()
	if s.ready.Load() {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(1387370083)"); err != nil {
		return err
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NOT NULL", pgNamespace).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err = tx.ExecContext(ctx, "CREATE SCHEMA "+pgx.Identifier{pgNamespace}.Sanitize()); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, postgresSchema); err != nil {
			return err
		}
	}
	// Upgrade an existing, recognized schema under the same lock as
	// creation. Skip ALTER entirely on future restarts.
	var aliases bool
	var columns int
	if err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid='prices'::regclass AND attname='alias' AND NOT attisdropped),
		(SELECT count(*) FROM pg_catalog.pg_attribute WHERE attrelid='prices'::regclass AND attname IN ('cached_input','reasoning') AND NOT attisdropped) +
		(SELECT count(*) FROM pg_catalog.pg_attribute WHERE attrelid='ledger'::regclass AND attname IN ('cached_input_rate','reasoning_rate','cached_tokens','reasoning_tokens') AND NOT attisdropped)
		FROM ledger_currency WHERE id=1 AND version=1 AND code IN ('CNY','USD')`).Scan(&aliases, &columns); err != nil {
		return err
	}
	if !aliases {
		if _, err = tx.ExecContext(ctx, aliasSchema); err != nil {
			return err
		}
	}
	if columns == 0 {
		if _, err = tx.ExecContext(ctx, strings.ReplaceAll(rateSchema, " INTEGER ", " BIGINT ")); err != nil {
			return err
		}
	} else if columns != 6 {
		return errors.New("incomplete PostgreSQL billing rates schema")
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.ready.Store(true)
	return nil
}

func pgError(err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return ErrConflict
		case "22003":
			return ErrInvalid
		}
		return fmt.Errorf("billing PostgreSQL query failed (SQLSTATE %s)", pg.Code)
	}
	var conn *pgconn.ConnectError
	if errors.As(err, &conn) {
		return errPostgres
	}
	return err
}

func postgresLedger(m mode, fn func(*sql.Tx, string) error) error {
	s, err := postgresPool()
	if err != nil {
		return err
	}
	timeout := 30 * time.Second
	if m == migrate {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err = s.initialize(ctx); err != nil {
		return pgError(err)
	}
	// A single snapshot for history, balances and held funds. Writes
	// use conditional UPDATEs and row locks at READ COMMITTED.
	opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	if m == read {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return pgError(err)
	}
	defer tx.Rollback()
	if m == migrate {
		if _, err = tx.Exec("SET LOCAL statement_timeout='30min'"); err != nil {
			return pgError(err)
		}
		if _, err = tx.Exec("LOCK TABLE ledger_currency,orgs,org_admins,keys,prices,ledger IN ACCESS EXCLUSIVE MODE"); err != nil {
			return pgError(err)
		}
	}
	var currency string
	var version int
	if err = tx.QueryRow("SELECT code,version FROM ledger_currency WHERE id=1").Scan(&currency, &version); err != nil || version != 1 || (currency != defaultCurrency && currency != legacyCurrency) {
		return errors.New("invalid billing PostgreSQL schema or currency")
	}
	if err = fn(tx, currency); err != nil {
		return pgError(err)
	}
	return pgError(tx.Commit())
}
