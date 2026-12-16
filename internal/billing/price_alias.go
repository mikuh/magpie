package billing

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/yetone/magpie/internal/lazyre"
)

// NULL represents an unassigned alias. Both databases accept the same
// additive change without rewriting the ledger's currency or history.
const aliasSchema = `
ALTER TABLE prices ADD COLUMN alias TEXT CHECK(alias<>'' AND alias<>model);
CREATE UNIQUE INDEX price_alias ON prices(alias) WHERE alias IS NOT NULL;
`

// SQLite STRICT calls its signed 64-bit type INTEGER. PostgreSQL uses
// BIGINT. All six columns are installed together in one transaction.
const rateSchema = `
ALTER TABLE prices ADD COLUMN cached_input INTEGER CHECK(cached_input>=0);
ALTER TABLE prices ADD COLUMN reasoning INTEGER CHECK(reasoning>=0);
ALTER TABLE ledger ADD COLUMN cached_input_rate INTEGER CHECK(cached_input_rate>=0);
ALTER TABLE ledger ADD COLUMN reasoning_rate INTEGER CHECK(reasoning_rate>=0);
ALTER TABLE ledger ADD COLUMN cached_tokens INTEGER CHECK(cached_tokens>=0);
ALTER TABLE ledger ADD COLUMN reasoning_tokens INTEGER CHECK(reasoning_tokens>=0);
`

var aliasPattern = lazyre.New(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,127}$`)

func validAlias(s string) bool {
	return aliasPattern.MatchString(s) && !strings.HasSuffix(s, "/")
}

// Old SQLite files remain readable without changes until the next price
// edit. PostgreSQL installs this column once during pool initialization.
func priceColumns(tx *sql.Tx) (bool, bool, error) {
	if usePostgres() {
		return true, true, nil
	}
	return sqlitePriceColumns(tx)
}

// Migration reads SQLite even when PostgreSQL is the configured backend.
func sqlitePriceColumns(tx *sql.Tx) (bool, bool, error) {
	var alias bool
	var count int
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('prices') WHERE name='alias'),
		(SELECT count(*) FROM pragma_table_info('prices') WHERE name IN ('cached_input','reasoning')) +
		(SELECT count(*) FROM pragma_table_info('ledger') WHERE name IN ('cached_input_rate','reasoning_rate','cached_tokens','reasoning_tokens'))`).Scan(&alias, &count)
	if err == nil && count != 0 && count != 6 {
		err = errors.New("incomplete SQLite billing rates schema")
	}
	return alias, count == 6, err
}

// Model IDs and aliases share one namespace, also for disabled prices.
// Serialize edits before checking both directions of a collision. SQLite
// already holds the writer lock. PostgreSQL readers can still reserve.
func checkPriceNames(tx *sql.Tx, model, alias string) error {
	if usePostgres() {
		if _, err := tx.Exec("LOCK TABLE prices IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
	} else {
		hasAlias, hasRates, err := sqlitePriceColumns(tx)
		if err != nil {
			return err
		}
		if !hasAlias {
			if _, err := tx.Exec(aliasSchema); err != nil {
				return err
			}
		}
		if !hasRates {
			if _, err := tx.Exec(rateSchema); err != nil {
				return err
			}
		}
	}
	var conflict bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM prices WHERE alias=$1 OR model=$2 OR (alias=$2 AND model<>$1))`, model, alias).Scan(&conflict)
	if err != nil {
		return err
	}
	if conflict || alias == model {
		return ErrConflict
	}
	return nil
}
