package billing

import (
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"time"
)

type Filter struct {
	Kind, KeyID, From, To, BeforeID string
}

// ParseFilter accepts only filters shared by both consoles. In particular
// the organization portal may never choose an organization by query string.
func ParseFilter(q url.Values) (Filter, error) {
	var f Filter
	params := map[string]*string{"kind": &f.Kind, "keyID": &f.KeyID, "from": &f.From, "to": &f.To, "beforeID": &f.BeforeID}
	for key, values := range q {
		if len(values) != 1 || params[key] == nil || values[0] == "" {
			return Filter{}, ErrInvalid
		}
		*params[key] = values[0]
	}
	return f, nil
}

type Totals struct {
	Count    int64  `json:"count"`
	Calls    int64  `json:"calls"`
	Input    int64  `json:"input"`
	Output   int64  `json:"output"`
	Spent    string `json:"spent"`
	Credited string `json:"credited"`
}

type Report struct {
	Page
	Totals Totals `json:"totals"`
	More   bool   `json:"more"`
	// Only charge reports include trends. Empty series encode as arrays.
	Daily   []TrendPoint `json:"daily,omitzero"`
	Monthly []TrendPoint `json:"monthly,omitzero"`
}

var (
	Shanghai      = time.FixedZone("UTC+8", 8*3600)
	ErrExportSize = errors.New("too many rows to export")
)

// Dates are inclusive calendar days in China. Use a half-open range on
// the indexed posting timestamp, including the last microsecond of To.
func (f Filter) where(orgID string, export bool) (string, []any, error) {
	if export && f.BeforeID != "" {
		return "", nil, ErrInvalid
	}
	if f.Kind != "" && f.Kind != "charge" && f.Kind != "credit" || f.Kind == "credit" && f.KeyID != "" || f.From != "" && f.To != "" && f.From > f.To {
		return "", nil, ErrInvalid
	}
	where := posted
	var args []any
	add := func(field string, arg any) {
		args = append(args, arg)
		where += " AND " + field + "$" + strconv.Itoa(len(args))
	}
	if orgID != "" {
		add("org_id=", orgID)
	}
	if f.Kind != "" {
		add("kind=", f.Kind)
	}
	if f.KeyID != "" {
		add("key_id=", f.KeyID)
	}
	for i, date := range []string{f.From, f.To} {
		if date == "" {
			continue
		}
		d, err := time.ParseInLocation(time.DateOnly, date, Shanghai)
		if err != nil {
			return "", nil, ErrInvalid
		}
		if i == 0 {
			add("at>=", d.UnixMicro())
		} else {
			add("at<", d.AddDate(0, 0, 1).UnixMicro())
		}
	}
	return where, args, nil
}

// AdminReport takes its scope only from the authenticated tenant.
func AdminReport(secret string, f Filter, export bool) (Report, error) {
	var out Report
	err := withAdmin(secret, read, func(tx *sql.Tx, orgID, currency string) error {
		where, args, err := f.where(orgID, export)
		if err != nil {
			return err
		}
		out.Currency = currency
		return out.load(tx, where, args, f, export, false)
	})
	if err != nil {
		return Report{}, err
	}
	return out, nil
}

// PlatformReport is for the signed-in platform administrator only.
// An empty orgID covers the entire ledger, including disabled accounts.
func PlatformReport(orgID string, f Filter, export bool) (Report, error) {
	if f.Kind == "" {
		return Report{}, ErrInvalid
	}
	where, args, err := f.where(orgID, export)
	if err != nil {
		return Report{}, err
	}
	var out Report
	err = withLedger(read, func(tx *sql.Tx, currency string) error {
		out.Currency = currency
		return out.load(tx, where, args, f, export, true)
	})
	if errors.Is(err, ErrNotFound) && f.BeforeID == "" {
		// A new SQLite installation has no ledger until the first write.
		out = Report{Page: Page{Currency: defaultCurrency, Entries: []Entry{}}, Totals: Totals{Spent: "0", Credited: "0"}}
		if !export && f.Kind == "charge" {
			out.Daily, out.Monthly = []TrendPoint{}, []TrendPoint{}
		}
		return out, nil
	}
	if err != nil {
		return Report{}, err
	}
	return out, nil
}

// Totals and trends ignore the cursor and share the page snapshot. Export
// every matching page or fail before handing out a partial statement.
func (out *Report) load(tx *sql.Tx, where string, args []any, f Filter, export, platform bool) error {
	var err error
	if !export && f.Kind == "charge" {
		if err := out.chargeTrends(tx, where, args); err != nil {
			return err
		}
	} else if !export {
		var spent, credited int64
		t := &out.Totals
		err = tx.QueryRow(`SELECT count(*),count(key_id),coalesce(sum(input),0),coalesce(sum(output),0),
				coalesce(sum(CASE WHEN kind='charge' THEN amount ELSE 0 END),0),
				coalesce(sum(CASE WHEN kind='credit' THEN amount ELSE 0 END),0)
				FROM ledger WHERE `+where, args...).Scan(&t.Count, &t.Calls, &t.Input, &t.Output, &spent, &credited)
		if err != nil {
			return err
		}
		t.Spent, t.Credited = money(spent), money(credited)
	}
	if f.BeforeID != "" {
		var at, seq int64
		n := len(args) + 1
		err = tx.QueryRow("SELECT at,seq FROM ledger WHERE "+where+" AND id=$"+strconv.Itoa(n), append(args, f.BeforeID)...).Scan(&at, &seq)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		where += " AND (at,seq)<($" + strconv.Itoa(n) + ",$" + strconv.Itoa(n+1) + ")"
		args = append(args, at, seq)
	}
	limit := 100
	if export {
		limit = 50_000
	}
	// Limit the ordered ledger rows before joining current display labels.
	// Never select operator idempotency keys or another tenant's key label.
	orgName, orgJoin := "''", ""
	if platform {
		orgName, orgJoin = "o.name", " JOIN orgs o ON o.id=l.org_id"
	}
	query := "''," + orgName + `,coalesce(k.name,''),coalesce(k.masked,'')
		FROM (SELECT * FROM ledger WHERE ` + where + " ORDER BY at DESC,seq DESC LIMIT " + strconv.Itoa(limit+1) + ") l" + orgJoin + `
		LEFT JOIN keys k ON k.org_id=l.org_id AND k.id=l.key_id ORDER BY l.at DESC,l.seq DESC`
	out.Entries, err = readEntries(tx, query, args...)
	if err != nil {
		return err
	}
	if len(out.Entries) > limit {
		if export {
			return ErrExportSize
		}
		out.More = true
		out.Entries = out.Entries[:limit]
	}
	return nil
}
