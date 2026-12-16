package billing

import (
	"database/sql"
	"errors"
	"time"
)

type Overview struct {
	Backend  string  `json:"backend"`
	Currency string  `json:"currency"`
	Orgs     []Org   `json:"orgs"`
	Keys     []Key   `json:"keys"`
	Prices   []Price `json:"prices"`
	Entries  []Entry `json:"entries"`
	Holds    []Entry `json:"holds"`
}

// Entry shows actual amounts for posted credits and charges, and estimates
// for open holds. Rates and factors describe this transaction's price.
type Entry struct {
	OrgName     string    `json:"orgName,omitempty"`
	KeyName     string    `json:"keyName,omitempty"`
	Masked      string    `json:"masked,omitempty"`
	ID          string    `json:"id"`
	OrgID       string    `json:"orgID"`
	KeyID       string    `json:"keyID"`
	At          time.Time `json:"at"`
	Kind        string    `json:"kind"`
	Amount      string    `json:"amount"`
	RequestID   string    `json:"requestID,omitempty"`
	Note        string    `json:"note"`
	Model       string    `json:"model"`
	Input       int64     `json:"input"`
	Output      int64     `json:"output"`
	InputRate   string    `json:"inputRate,omitempty"`
	OutputRate  string    `json:"outputRate,omitempty"`
	ModelFactor string    `json:"modelFactor,omitempty"`
	OrgFactor   string    `json:"orgFactor,omitempty"`
}

// An empty scope belongs only to the platform administrator. Tenant
// queries restrict both the aggregate and the key rows in the database.
func accounts(tx *sql.Tx, scope string) ([]Org, []Key, error) {
	orgs, keys := []Org{}, []Key{}
	admin := "false"
	if ok, err := adminsEnabled(tx); err != nil {
		return nil, nil, err
	} else if ok {
		admin = "EXISTS(SELECT 1 FROM org_admins a WHERE a.org_id=o.id)"
	}
	orgWhere, keyWhere := "", ""
	var args []any
	if scope != "" {
		orgWhere, keyWhere = " WHERE o.id=$1", " WHERE k.org_id=$1"
		args = []any{scope}
	}
	err := each(tx, `SELECT o.id,o.name,o.off,o.factor,o.credited,o.held,o.spent,
		coalesce(sum(k.input),0),coalesce(sum(k.output),0),coalesce(sum(k.calls),0),`+admin+
		" FROM orgs o LEFT JOIN keys k ON o.id=k.org_id"+orgWhere+" GROUP BY o.id ORDER BY o.name", func(rows *sql.Rows) error {
		var o Org
		var f, credited, held, spent int64
		if err := rows.Scan(&o.ID, &o.Name, &o.Off, &f, &credited, &held, &spent, &o.Input, &o.Output, &o.Calls, &o.AdminEnabled); err != nil {
			return err
		}
		o.Factor = decimal(f, factorPlaces)
		o.Spent, o.Held = money(spent), money(held)
		o.Debt = money(max(0, spent-credited))
		o.Balance = money(max(0, max(0, credited-spent)-held))
		orgs = append(orgs, o)
		return nil
	}, args...)
	if err != nil {
		return nil, nil, err
	}
	err = each(tx, "SELECT "+keyColumns+" FROM keys k"+keyWhere+" ORDER BY k.name,k.id", func(rows *sql.Rows) error {
		k, err := scanKey(rows)
		if err != nil {
			return err
		}
		keys = append(keys, k)
		return nil
	}, args...)
	return orgs, keys, err
}

// Snapshot reads lifetime totals, open holds and the latest 100 posted
// entries as of one transaction. Viewing a new installation creates no file.
func Snapshot() (Overview, error) {
	s := Overview{Backend: "sqlite", Currency: defaultCurrency, Orgs: []Org{}, Keys: []Key{}, Prices: []Price{}, Entries: []Entry{}, Holds: []Entry{}}
	err := withLedger(read, func(tx *sql.Tx, currency string) error {
		s.Currency = currency
		if usePostgres() {
			s.Backend = "postgres"
		}
		var err error
		s.Orgs, s.Keys, err = accounts(tx, "")
		if err != nil {
			return err
		}
		err = each(tx, "SELECT model,input,output,factor,off FROM prices ORDER BY model", func(rows *sql.Rows) error {
			var p Price
			var in, out, f int64
			if err := rows.Scan(&p.Model, &in, &out, &f, &p.Off); err != nil {
				return err
			}
			p.Input, p.Output, p.Factor = money(in), money(out), decimal(f, factorPlaces)
			s.Prices = append(s.Prices, p)
			return nil
		})
		if err != nil {
			return err
		}
		s.Holds, err = entries(tx, "kind='hold' ORDER BY at")
		if err != nil {
			return err
		}
		s.Entries, err = entries(tx, posted+newest)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return s, nil
	}
	if err != nil {
		return Overview{}, err
	}
	return s, nil
}

const (
	posted = "kind IN ('credit','charge')"
	newest = " ORDER BY at DESC,seq DESC LIMIT 100"
)

type Page struct {
	Currency string  `json:"currency"`
	Entries  []Entry `json:"entries"`
}

// HistoryPage lists one organization's posted entries newest first.
// The last ID on a page resumes just before that entry, even if several
// entries have the same timestamp or a new transaction arrives meanwhile.
func HistoryPage(orgID, beforeID string) (Page, error) {
	var page Page
	err := withLedger(read, func(tx *sql.Tx, currency string) error {
		page.Currency = currency
		const where = posted + " AND org_id=$1"
		var err error
		if beforeID == "" {
			var exists int
			if err = tx.QueryRow("SELECT 1 FROM orgs WHERE id=$1", orgID).Scan(&exists); err != nil {
				return err
			}
			page.Entries, err = entries(tx, where+newest, orgID)
		} else {
			var at, seq int64
			err = tx.QueryRow("SELECT at,seq FROM ledger WHERE "+where+" AND id=$2", orgID, beforeID).Scan(&at, &seq)
			if err != nil {
				return err
			}
			page.Entries, err = entries(tx, where+" AND (at,seq)<($2,$3)"+newest, orgID, at, seq)
		}
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Page{}, ErrNotFound
	}
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

const entryColumns = `SELECT l.id,l.org_id,coalesce(l.key_id,''),l.at,l.kind,l.amount,l.note,l.model,l.input,l.output,
	coalesce(l.input_rate,0),coalesce(l.output_rate,0),coalesce(l.model_factor,0),coalesce(l.org_factor,0),`

func entries(tx *sql.Tx, where string, args ...any) ([]Entry, error) {
	return readEntries(tx, entryColumns+"coalesce(l.request_id,''),'','','' FROM ledger l WHERE "+where, args...)
}

func readEntries(tx *sql.Tx, query string, args ...any) ([]Entry, error) {
	result := []Entry{}
	err := each(tx, query, func(rows *sql.Rows) error {
		var e Entry
		var at, n int64
		var r rates
		if err := rows.Scan(&e.ID, &e.OrgID, &e.KeyID, &at, &e.Kind, &n, &e.Note,
			&e.Model, &e.Input, &e.Output, &r.input, &r.output, &r.modelFactor, &r.orgFactor,
			&e.RequestID, &e.OrgName, &e.KeyName, &e.Masked); err != nil {
			return err
		}
		e.At, e.Amount = time.UnixMicro(at).UTC(), money(n)
		if e.Kind != "credit" {
			e.InputRate, e.OutputRate = money(r.input), money(r.output)
			e.ModelFactor, e.OrgFactor = decimal(r.modelFactor, factorPlaces), decimal(r.orgFactor, factorPlaces)
		}
		result = append(result, e)
		return nil
	}, args...)
	return result, err
}

func each(tx *sql.Tx, query string, scan func(*sql.Rows) error, args ...any) error {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
