package billing

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
)

// A customer admin credential cannot authenticate for a model call. Its
// prefix also prevents an invalid admin token falling back to loopback.
const adminPrefix = legacyPrefix + "admin-"

type AdminView struct {
	Currency string   `json:"currency"`
	Org      Org      `json:"org"`
	Keys     []Key    `json:"keys"`
	Models   []string `json:"models"`
}

// A legacy SQLite ledger remains readable without mutation. Create this
// additive table only when the operator first grants portal access.
func hasAdmins(tx *sql.Tx) (bool, error) {
	var ok bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='org_admins')").Scan(&ok)
	return ok, err
}

func adminsEnabled(tx *sql.Tx) (bool, error) {
	if usePostgres() {
		return true, nil
	}
	return hasAdmins(tx)
}

func RotateAdmin(orgID string) (string, error) {
	secret := randomID(adminPrefix, 32)
	hash := sha256.Sum256([]byte(secret))
	err := transact(write, func(tx *sql.Tx) error {
		if !usePostgres() {
			if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS org_admins(
				org_id TEXT PRIMARY KEY REFERENCES orgs,
				digest BLOB UNIQUE NOT NULL CHECK(length(digest)=32)
			) STRICT`); err != nil {
				return err
			}
		}
		return updateOne(tx, `INSERT INTO org_admins(org_id,digest) SELECT id,$1 FROM orgs WHERE id=$2
			ON CONFLICT(org_id) DO UPDATE SET digest=excluded.digest`, hash[:], orgID)
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

func RevokeAdmin(orgID string) error {
	return transact(write, func(tx *sql.Tx) error {
		var exists int
		err := tx.QueryRow("SELECT 1 FROM orgs WHERE id=$1", orgID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if ok, err := adminsEnabled(tx); err != nil || !ok {
			return err
		}
		_, err = tx.Exec("DELETE FROM org_admins WHERE org_id=$1", orgID)
		return err
	})
}

// withAdmin authenticates inside the transaction. The tenant comes
// exclusively from the digest. A rotation and a key edit serialize on
// the credential row, even when they reach different gateway processes.
func withAdmin(secret string, m mode, fn func(*sql.Tx, string, string) error) error {
	if len(secret) != len(adminPrefix)+64 || !strings.HasPrefix(secret, adminPrefix) {
		return ErrDenied
	}
	hash := sha256.Sum256([]byte(secret))
	entered := false
	err := withLedger(m, func(tx *sql.Tx, currency string) error {
		if ok, err := adminsEnabled(tx); err != nil {
			return err
		} else if !ok {
			return ErrDenied
		}
		query := `SELECT o.id FROM org_admins a JOIN orgs o ON o.id=a.org_id WHERE a.digest=$1 AND o.off=false`
		if m == write && usePostgres() {
			query += " FOR SHARE OF a,o"
		}
		var orgID string
		err := tx.QueryRow(query, hash[:]).Scan(&orgID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if orgID == "" {
			return ErrDenied
		}
		entered = true
		return fn(tx, orgID, currency)
	})
	if !entered && errors.Is(err, ErrNotFound) {
		return ErrDenied
	}
	return err
}

func AdminOverview(secret string) (AdminView, error) {
	var result AdminView
	err := withAdmin(secret, read, func(tx *sql.Tx, orgID, currency string) error {
		orgs, keys, err := accounts(tx, orgID)
		if err != nil {
			return err
		}
		if len(orgs) != 1 {
			return ErrDenied
		}
		models, err := activeModels(tx)
		if err != nil {
			return err
		}
		result = AdminView{Currency: currency, Org: orgs[0], Keys: keys, Models: models}
		return nil
	})
	if err != nil {
		return AdminView{}, err
	}
	return result, nil
}

func AdminIssueKey(secret, name string) (Key, string, error) {
	return issueKey("", name, secret, true)
}

func AdminSetKeyOff(secret, id string, off bool) error {
	return withAdmin(secret, write, func(tx *sql.Tx, orgID, _ string) error {
		if archivedKey(id) {
			return ErrNotFound
		}
		return updateOne(tx, "UPDATE keys SET off=$1 WHERE id=$2 AND org_id=$3", off, id, orgID)
	})
}
