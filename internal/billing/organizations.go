package billing

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Balance is immediately spendable, after deducting outstanding reservations.
// Debt is actual spend beyond total funding. Future credits first clear it.
type Org struct {
	AdminEnabled bool   `json:"adminEnabled"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	Factor       string `json:"factor"`
	Off          bool   `json:"off"`
	Balance      string `json:"balance"`
	Held         string `json:"held"`
	Debt         string `json:"debt"`
	Spent        string `json:"spent"`
	Input        int64  `json:"input"`
	Output       int64  `json:"output"`
	Calls        int64  `json:"calls"`
}

// Historical imports use disabled, non-authenticating identities to
// preserve per-key statements without importing customer credentials.
func archivedKey(id string) bool { return strings.HasPrefix(id, "archive_") }

type Key struct {
	Archived bool   `json:"archived,omitempty"`
	Copyable bool   `json:"copyable"`
	ID       string `json:"id"`
	OrgID    string `json:"orgID"`
	Name     string `json:"name"`
	Masked   string `json:"masked"`
	Off      bool   `json:"off"`
	Spent    string `json:"spent"`
	Input    int64  `json:"input"`
	Output   int64  `json:"output"`
	Calls    int64  `json:"calls"`
}

func validText(s string, limit int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit && strings.IndexFunc(s, unicode.IsControl) < 0
}

func CreateOrg(name, multiplier string) (Org, error) {
	name = strings.TrimSpace(name)
	if name == "" || !validText(name, 100) {
		return Org{}, ErrInvalid
	}
	f, err := factor(multiplier)
	if err != nil {
		return Org{}, err
	}
	o := Org{ID: randomID("org_", 16), Name: name, Factor: decimal(f, factorPlaces),
		Balance: "0", Held: "0", Debt: "0", Spent: "0"}
	err = transact(create, func(tx *sql.Tx) error {
		err := updateOne(tx, "INSERT INTO orgs(id,name,factor) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", o.ID, name, f)
		if errors.Is(err, ErrNotFound) {
			return ErrConflict
		}
		return err
	})
	if err != nil {
		return Org{}, err
	}
	return o, nil
}

func UpdateOrg(id, name, multiplier string, off bool) error {
	name = strings.TrimSpace(name)
	if name == "" || !validText(name, 100) {
		return ErrInvalid
	}
	f, err := factor(multiplier)
	if err != nil {
		return err
	}
	return transact(write, func(tx *sql.Tx) error {
		var other string
		err := tx.QueryRow("SELECT id FROM orgs WHERE name=$1 AND id<>$2", name, id).Scan(&other)
		if err == nil {
			return ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return updateOne(tx, "UPDATE orgs SET name=$1, factor=$2, off=$3 WHERE id=$4", name, f, off, id)
	})
}

// IssueKey returns the 256-bit secret. Only the digest and masked
// suffix are ever sent to the database.
func IssueKey(orgID, name string) (Key, string, error) {
	return issueKey(orgID, name, "", false)
}

func issueKey(orgID, name, adminSecret string, asAdmin bool) (Key, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !validText(name, 100) {
		return Key{}, "", ErrInvalid
	}
	var secret string
	k := Key{ID: randomID("key_", 16), OrgID: orgID, Name: name, Copyable: true, Spent: "0"}
	save := func(tx *sql.Tx) error {
		master, err := issuingKey(tx)
		if err != nil {
			return err
		}
		secret = deriveKey(master, k.OrgID, k.ID)
		digest := sha256.Sum256([]byte(secret))
		k.Masked = Prefix + "…" + secret[len(secret)-6:]
		return updateOne(tx, `INSERT INTO keys(id,org_id,name,digest,masked)
			SELECT $1,id,$2,$3,$4 FROM orgs WHERE id=$5`, k.ID, name, digest[:], k.Masked, k.OrgID)
	}
	var err error
	if asAdmin {
		err = withAdmin(adminSecret, write, func(tx *sql.Tx, id, _ string) error {
			k.OrgID = id
			return save(tx)
		})
	} else {
		err = transact(write, save)
	}
	if err != nil {
		return Key{}, "", err
	}
	return k, secret, nil
}

func SetKeyOff(id string, off bool) error {
	if archivedKey(id) {
		return ErrNotFound
	}
	return transact(write, func(tx *sql.Tx) error {
		return updateOne(tx, "UPDATE keys SET off=$1 WHERE id=$2", off, id)
	})
}

const keyColumns = "k.id,k.org_id,k.name,k.masked,k.off,k.spent,k.input,k.output,k.calls"

func scanKey(row interface{ Scan(...any) error }) (Key, error) {
	var k Key
	var spent int64
	err := row.Scan(&k.ID, &k.OrgID, &k.Name, &k.Masked, &k.Off, &spent, &k.Input, &k.Output, &k.Calls)
	k.Archived = archivedKey(k.ID)
	k.Copyable = !k.Archived && strings.HasPrefix(k.Masked, Prefix)
	k.Spent = money(spent)
	return k, err
}

func Authenticate(secret string) (Key, error) {
	if !(len(secret) == len(Prefix)+64 && strings.HasPrefix(secret, Prefix) ||
		len(secret) == len(legacyPrefix)+64 && strings.HasPrefix(secret, legacyPrefix)) {
		return Key{}, ErrDenied
	}
	digest := sha256.Sum256([]byte(secret))
	var k Key
	err := transact(read, func(tx *sql.Tx) error {
		var err error
		k, err = scanKey(tx.QueryRow("SELECT "+keyColumns+`
			FROM keys k JOIN orgs o ON o.id=k.org_id WHERE k.digest=$1 AND k.off=false AND o.off=false`, digest[:]))
		return err
	})
	if k.Archived || errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return Key{}, ErrDenied
	}
	if err != nil {
		return Key{}, err
	}
	return k, nil
}
