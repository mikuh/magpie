package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/yetone/magpie/internal/appdir"
)

const (
	Prefix       = "sk-org-"
	legacyPrefix = "sk-magpie-org-"
	keyFileEnv   = "MAGPIE_BILLING_KEY_FILE"
)

var errKeyFile = errors.New("organization API key material is unavailable or does not match the ledger")

// HasKeyPrefix recognizes both generations, including malformed keys and
// portal credentials. None may fall through to unmetered local access.
func HasKeyPrefix(value string) bool {
	return strings.HasPrefix(value, Prefix) || strings.HasPrefix(value, legacyPrefix)
}

// The random key ID makes each issue independent, even for duplicate names.
// Only explicit issuance and copy requests need this server secret. Ordinary
// authentication still uses the ledger digest, including for legacy clients.
func deriveKey(master []byte, orgID, id string) string {
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte("organization-api-key/v1\x00" + orgID + "\x00" + id))
	return Prefix + hex.EncodeToString(mac.Sum(nil))
}

func keyFile(create bool) ([]byte, error) {
	path, configured := os.LookupEnv(keyFileEnv)
	if !configured {
		path = filepath.Join(appdir.Config(), "billing.key")
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !configured && create {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, errKeyFile
		}
		// Never overwrite an existing key, even if another ledger sharing
		// this config directory also initializes its file at the same time.
		f, openErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if openErr == nil {
			_, err = f.WriteString(randomID("", 32) + "\n")
			if err == nil {
				err = f.Sync()
			}
			if closeErr := f.Close(); err != nil || closeErr != nil {
				return nil, errKeyFile
			}
		} else if !errors.Is(openErr, os.ErrExist) {
			return nil, errKeyFile
		}
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, errKeyFile
	}
	raw := strings.TrimSuffix(string(b), "\n")
	if len(raw) != 64 {
		return nil, errKeyFile
	}
	master, err := hex.DecodeString(raw)
	if err != nil {
		return nil, errKeyFile
	}
	return master, nil
}

func checkedKey(master []byte, orgID, id string, digest []byte) (string, error) {
	value := deriveKey(master, orgID, id)
	sum := sha256.Sum256([]byte(value))
	if !hmac.Equal(sum[:], digest) {
		return "", errKeyFile
	}
	return value, nil
}

// Check an existing derived key before issuing another. A missing or
// replaced file must not silently split one ledger across different roots.
// Serialize issuance only, never authentication, reserves or settlement.
func issuingKey(tx *sql.Tx) ([]byte, error) {
	if usePostgres() {
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock(1387370084)"); err != nil {
			return nil, err
		}
	}
	var id, orgID string
	var digest []byte
	err := tx.QueryRow("SELECT id,org_id,digest FROM keys WHERE masked LIKE $1 LIMIT 1", Prefix+"%").Scan(&id, &orgID, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return keyFile(true)
	}
	if err != nil {
		return nil, err
	}
	master, err := keyFile(false)
	if err != nil {
		return nil, err
	}
	if _, err = checkedKey(master, orgID, id, digest); err != nil {
		return nil, err
	}
	return master, nil
}

// RevealKey is restricted to the platform administrator. The tenant
// endpoint must use AdminRevealKey, which takes its scope from withAdmin.
func RevealKey(id string) (string, error) {
	var value string
	err := transact(read, func(tx *sql.Tx) error {
		return revealKey(tx, "", id, &value)
	})
	if err != nil {
		return "", err
	}
	return value, nil
}

func AdminRevealKey(secret, id string) (string, error) {
	var value string
	err := withAdmin(secret, read, func(tx *sql.Tx, orgID, _ string) error {
		return revealKey(tx, orgID, id, &value)
	})
	if err != nil {
		return "", err
	}
	return value, nil
}

func revealKey(tx *sql.Tx, scope, id string, value *string) error {
	var orgID, masked string
	var digest []byte
	query := "SELECT org_id,masked,digest FROM keys WHERE id=$1"
	args := []any{id}
	if scope != "" {
		query += " AND org_id=$2"
		args = append(args, scope)
	}
	err := tx.QueryRow(query, args...).Scan(&orgID, &masked, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if archivedKey(id) || !strings.HasPrefix(masked, Prefix) {
		return ErrNotFound
	}
	master, err := keyFile(false)
	if err != nil {
		return err
	}
	*value, err = checkedKey(master, orgID, id, digest)
	return err
}
