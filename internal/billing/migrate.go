package billing

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// Migration counts the records copied by Migrate, including released holds
// and the original credit receipts in Entries.
type Migration struct {
	Currency                                   string
	Orgs, Keys, Admins, Prices, Entries, Holds int64
}

var (
	errNotEmpty = errors.New("the PostgreSQL billing ledger already has data. Choose an empty destination")
	errTotals   = errors.New("billing totals disagree with the transaction history. Reconcile the SQLite ledger before migrating")
)

// Migrate copies the local ledger to an empty PostgreSQL destination. Stop
// all writers first. The SQLite lock protects the snapshot until the
// PostgreSQL commit, but cannot stop an old gateway writing after cutover.
func Migrate() (Migration, error) {
	if os.Getenv(postgresEnv) == "" && os.Getenv(postgresEnv+"_FILE") == "" {
		return Migration{}, errors.New("set " + postgresEnv + " or " + postgresEnv + "_FILE to choose a PostgreSQL destination")
	}
	var summary Migration
	// Driver errors may include connection details and record values. Only
	// pass the stage or one of the explicit validation failures to the CLI.
	failed := errors.New("cannot open or validate the local SQLite billing.db")
	err := sqliteLedger(write, func(src *sql.Tx, currency string) error {
		admins, err := hasAdmins(src)
		if err != nil {
			return err
		}
		summary.Currency = currency
		failed = errors.New("cannot initialize or commit the PostgreSQL migration. Check the connection, permissions and destination before retrying")
		err = postgresLedger(migrate, func(dst *sql.Tx, current string) error {
			if err := copyLedger(src, dst, &summary, admins, current); err != nil {
				failed = err
				return err
			}
			return nil
		})
		if err == nil {
			failed = errors.New("PostgreSQL committed but closing the SQLite transaction failed. Verify both ledgers before starting the gateway")
		}
		return err
	})
	if err != nil {
		return Migration{}, failed
	}
	return summary, nil
}

func copyLedger(src, dst *sql.Tx, m *Migration, admins bool, current string) error {
	var occupied bool
	if err := dst.QueryRow(`SELECT EXISTS(SELECT 1 FROM orgs) OR EXISTS(SELECT 1 FROM keys)
		OR EXISTS(SELECT 1 FROM prices) OR EXISTS(SELECT 1 FROM ledger) OR EXISTS(SELECT 1 FROM org_admins)`).Scan(&occupied); err != nil {
		return errors.New("cannot verify the PostgreSQL destination is empty")
	}
	if occupied {
		return errNotEmpty
	}
	if m.Currency != current {
		if err := updateOne(dst, "UPDATE ledger_currency SET code=$1 WHERE id=1", m.Currency); err != nil {
			return errors.New("cannot preserve the source currency in PostgreSQL")
		}
	}
	priceFields := `model,input,output,factor,"off"`
	ledgerFields := "seq,id,at,org_id,key_id,kind,amount,request_id,note,model,input,output,input_rate,output_rate,model_factor,org_factor"
	aliases, rates, err := sqlitePriceColumns(src)
	if err != nil {
		return errors.New("cannot read the SQLite price schema")
	}
	if aliases {
		priceFields += ",alias"
	}
	if rates {
		priceFields += ",cached_input,reasoning"
		ledgerFields += ",cached_input_rate,reasoning_rate,cached_tokens,reasoning_tokens"
	}
	for _, table := range []struct {
		name, columns string
		count         *int64
	}{
		{"orgs", `id,name,factor,"off",credited,held,spent`, &m.Orgs},
		{"keys", `id,org_id,name,digest,masked,"off",input,output,calls,spent`, &m.Keys},
		{"org_admins", "org_id,digest", &m.Admins},
		{"prices", priceFields, &m.Prices},
		{"ledger", ledgerFields, &m.Entries},
	} {
		if table.name == "org_admins" && !admins {
			continue
		}
		if err := copyTable(src, dst, table.name, table.columns, table.count); err != nil {
			return fmt.Errorf("could not copy and verify billing table %s", table.name)
		}
	}

	var conflict bool
	if err := dst.QueryRow("SELECT EXISTS(SELECT 1 FROM prices a JOIN prices p ON a.alias=p.model)").Scan(&conflict); err != nil || conflict {
		return errors.New("cannot verify that model aliases are distinct from price IDs")
	}
	var mismatched bool
	if err := dst.QueryRow(checkImportedTotals).Scan(&mismatched); err != nil {
		return errors.New("cannot verify the imported organization and key totals")
	}
	if mismatched {
		return errTotals
	}
	var last int64
	if err := dst.QueryRow("SELECT coalesce(max(seq),0), count(*) FILTER (WHERE kind='hold') FROM ledger").Scan(&last, &m.Holds); err != nil || last < 0 || last == math.MaxInt64 {
		return errors.New("cannot determine the next ledger sequence number")
	}
	// RESTART is transactional, unlike setval. Preserve the imported order
	// even for ties in timestamps or an open hold settled after migration.
	if _, err := dst.Exec("ALTER TABLE ledger ALTER COLUMN seq RESTART WITH " + strconv.FormatInt(last+1, 10)); err != nil {
		return errors.New("cannot initialize the PostgreSQL billing sequence")
	}
	return nil
}

// copyTable streams bounded batches from SQLite. Table and column names are
// constants above, and all record values go through query parameters.
func copyTable(src, dst *sql.Tx, name, columns string, count *int64) error {
	rows, err := src.Query("SELECT " + columns + " FROM " + name)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols := strings.Split(columns, ",")
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range ptrs {
		ptrs[i] = &values[i]
	}
	const batch = 256
	args := make([]any, 0, batch*len(cols))
	var sqlText strings.Builder
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		result, err := dst.Exec(sqlText.String(), args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n != int64(len(args)/len(cols)) {
			return errors.New("incomplete billing insert")
		}
		*count += n
		args = args[:0]
		sqlText.Reset()
		return nil
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if len(args) == 0 {
			sqlText.WriteString("INSERT INTO " + name + " (" + columns + ") VALUES ")
		} else {
			sqlText.WriteByte(',')
		}
		sqlText.WriteByte('(')
		for i, v := range values {
			if cols[i] == "alias" && v != nil {
				if alias, ok := v.(string); !ok || !validAlias(alias) {
					return errors.New("invalid model alias")
				}
			}
			if cols[i] == `"off"` {
				n, ok := v.(int64)
				if !ok || n != 0 && n != 1 {
					return errors.New("invalid enabled state")
				}
				v = n == 1
			}
			if i > 0 {
				sqlText.WriteByte(',')
			}
			args = append(args, v)
			sqlText.WriteByte('$')
			sqlText.WriteString(strconv.Itoa(len(args)))
		}
		sqlText.WriteByte(')')
		if len(args) == cap(args) {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

// Check denormalized balances, including outstanding holds, against the
// receipts and charges. A key may never have calls under another org.
const checkImportedTotals = `
WITH org_totals AS (
	SELECT org_id, sum(amount) FILTER (WHERE kind='credit') AS credited,
		sum(amount) FILTER (WHERE kind='hold') AS held, sum(amount) FILTER (WHERE kind='charge') AS spent
	FROM ledger GROUP BY org_id
), key_totals AS (
	SELECT key_id,count(*) AS calls,sum(input) AS input,sum(output) AS output,sum(amount) AS spent
	FROM ledger WHERE kind='charge' GROUP BY key_id
)
SELECT EXISTS (
	SELECT 1 FROM orgs o LEFT JOIN org_totals t ON o.id=t.org_id
	WHERE o.credited<>coalesce(t.credited,0) OR o.held<>coalesce(t.held,0) OR o.spent<>coalesce(t.spent,0)
) OR EXISTS (
	SELECT 1 FROM keys k LEFT JOIN key_totals t ON k.id=t.key_id
	WHERE k.calls<>coalesce(t.calls,0) OR k.input<>coalesce(t.input,0) OR k.output<>coalesce(t.output,0) OR k.spent<>coalesce(t.spent,0)
) OR EXISTS (
	SELECT 1 FROM ledger l LEFT JOIN keys k ON l.key_id=k.id
	WHERE l.kind<>'credit' AND l.org_id IS DISTINCT FROM k.org_id
)`
