package billing

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/appdir"
)

func TestCopyOrganizationKeys(t *testing.T) { copyOrganizationKeys(t) }

func TestPostgresCopyOrganizationKeys(t *testing.T) {
	postgresTest(t)
	copyOrganizationKeys(t)
}

func copyOrganizationKeys(t *testing.T) {
	org, k, original := fixture(t)
	token, err := RotateAdmin(org.ID)
	check(t, err)
	second, other, err := AdminIssueKey(token, k.Name)
	check(t, err)
	if original == other || len(original) != 71 || !strings.HasPrefix(original, "sk-org-") || !k.Copyable ||
		!second.Copyable || k.Masked != "sk-org-…"+original[len(original)-6:] {
		t.Fatal("expected independent unbranded keys with matching masked suffixes")
	}
	check(t, UpdateOrg(org.ID, "renamed", "1.2", false))
	for range 2 {
		got, err := RevealKey(second.ID)
		check(t, err)
		tenant, err := AdminRevealKey(token, k.ID)
		check(t, err)
		if got != other || tenant != original {
			t.Fatal("repeat copy changed a secret")
		}
	}
	check(t, SetKeyOff(k.ID, true))
	copied, err := AdminRevealKey(token, k.ID)
	check(t, err)
	if copied != original {
		t.Fatal("disabled key changed")
	}
	if _, err := Authenticate(copied); !errors.Is(err, ErrDenied) {
		t.Fatal("copy reenabled a disabled key")
	}
	check(t, SetKeyOff(k.ID, false))
	// A pre-upgrade row has only a digest and keeps its original identity.
	old := randomID("sk-magpie-org-", 32)
	digest := sha256.Sum256([]byte(old))
	check(t, transact(write, func(tx *sql.Tx) error {
		return updateOne(tx, "INSERT INTO keys(id,org_id,name,digest,masked) VALUES($1,$2,$3,$4,$5)",
			"legacy", org.ID, "legacy", digest[:], legacyPrefix+"…"+old[len(old)-6:])
	}))
	legacy, err := Authenticate(old)
	check(t, err)
	if legacy.Copyable || legacy.ID != "legacy" {
		t.Fatal("legacy key flagged as recoverable")
	}
	if v, err := AdminRevealKey(token, legacy.ID); v != "" || !errors.Is(err, ErrNotFound) {
		t.Fatal("legacy key returned secret material")
	}
	if v, err := RevealKey(legacy.ID); v != "" || !errors.Is(err, ErrNotFound) {
		t.Fatal("platform returned a legacy key")
	}
	file := filepath.Join(appdir.Config(), "billing.key")
	master, err := os.ReadFile(file)
	check(t, err)
	st, err := os.Stat(file)
	check(t, err)
	if runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		t.Fatal("billing key readable by another user")
	}
	view, err := AdminOverview(token)
	check(t, err)
	excludesSecrets(t, view, original, other, old, strings.TrimSpace(string(master)))
	excludesSecrets(t, overview(t), original, other, old, strings.TrimSpace(string(master)))
	if !usePostgres() {
		db, err := os.ReadFile(filepath.Join(appdir.Config(), "billing.db"))
		check(t, err)
		if bytes.Contains(db, bytes.TrimSpace(master)) || bytes.Contains(db, []byte(original)) {
			t.Fatal("plaintext key material in ledger")
		}
	}
	// A lost or wrong file cannot produce a substitute secret or a
	// second set of keys. Existing clients still authenticate by digest.
	check(t, os.Remove(file))
	for _, bad := range []string{"", "broken", randomID("", 32)} {
		if bad != "" {
			check(t, os.WriteFile(file, []byte(bad), 0600))
		}
		if v, err := RevealKey(k.ID); v != "" || !errors.Is(err, errKeyFile) {
			t.Fatal("unverified key returned")
		}
		if _, v, err := AdminIssueKey(token, "other"); v != "" || !errors.Is(err, errKeyFile) {
			t.Fatal("issued a key under a different root")
		}
		if bad == "" {
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("missing key silently replaced")
			}
		}
		_, err := Authenticate(original)
		check(t, err)
	}
	check(t, os.WriteFile(file, master, 0600))
	if got, err := RevealKey(k.ID); err != nil || got != original {
		t.Fatal("restored server key did not restore copying")
	}
	check(t, UpdateOrg(org.ID, "renamed", "1", true))
	if v, err := AdminRevealKey(token, k.ID); v != "" || !errors.Is(err, ErrDenied) {
		t.Fatal("disabled tenant could copy a key")
	}
}

func TestCopyConfiguredKeyFile(t *testing.T) {
	db := home(t)
	o, err := CreateOrg("test", "1")
	check(t, err)
	file := filepath.Join(t.TempDir(), "secret")
	t.Setenv(keyFileEnv, file)
	if _, v, err := IssueKey(o.ID, "first"); err == nil || v != "" {
		t.Fatal("missing configured file accepted")
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a configured key file")
	}
	check(t, os.WriteFile(file, []byte(randomID("", 32)), 0600))
	k, original, err := IssueKey(o.ID, "first")
	check(t, err)
	if got, err := RevealKey(k.ID); err != nil || got != original {
		t.Fatal("explicit key file ignored")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(db), "billing.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected local key file")
	}
}
