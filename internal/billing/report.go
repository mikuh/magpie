package billing

import (
	"database/sql"
	"errors"
	"strconv"
	"time"
)

type Filter struct {
	Kind, KeyID, From, To, BeforeID string
}

type Totals struct {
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
}

var (
	Shanghai      = time.FixedZone("UTC+8", 8*3600)
	ErrExportSize = errors.New("too many rows to export")
)

// Dates are inclusive calendar days in China. Use a half-open range on
// the indexed posting timestamp, including the last microsecond of To.
func (f Filter) where(orgID string) (string, []any, error) {
	if f.Kind != "" && f.Kind != "charge" && f.Kind != "credit" || f.Kind == "credit" && f.KeyID != "" || f.From != "" && f.To != "" && f.From > f.To {
		return "", nil, ErrInvalid
	}
	where := posted + " AND org_id=$1"
	args := []any{orgID}
	add := func(field string, arg any) {
		args = append(args, arg)
		where += " AND " + field + "$" + strconv.Itoa(len(args))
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

// AdminReport uses a single consistent snapshot. Totals ignore the cursor.
// Exports include all matching pages, or return an explicit size error
// before handing out a partial statement. No database lock spans HTTP I/O.
func AdminReport(secret string, f Filter, export bool) (Report, error) {
	var out Report
	err := withAdmin(secret, read, func(tx *sql.Tx, orgID, currency string) error {
		if export && f.BeforeID != "" {
			return ErrInvalid
		}
		where, args, err := f.where(orgID)
		if err != nil {
			return err
		}
		out.Currency = currency
		if !export {
			var spent, credited int64
			t := &out.Totals
			err = tx.QueryRow(`SELECT count(key_id),coalesce(sum(input),0),coalesce(sum(output),0),
				coalesce(sum(CASE WHEN kind='charge' THEN amount ELSE 0 END),0),
				coalesce(sum(CASE WHEN kind='credit' THEN amount ELSE 0 END),0)
				FROM ledger WHERE `+where, args...).Scan(&t.Calls, &t.Input, &t.Output, &spent, &credited)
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
		out.Entries, err = entries(tx, where+" ORDER BY at DESC,seq DESC LIMIT "+strconv.Itoa(limit+1), args...)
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
		// Never expose an operator's idempotency key. Names and masked
		// suffixes must come from this tenant even for historical keys.
		labels := map[string][2]string{}
		if f.Kind != "credit" && len(out.Entries) > 0 {
			err = each(tx, "SELECT id,name,masked FROM keys WHERE org_id=$1", func(r *sql.Rows) error {
				var id, name, masked string
				if err := r.Scan(&id, &name, &masked); err != nil {
					return err
				}
				labels[id] = [2]string{name, masked}
				return nil
			}, orgID)
			if err != nil {
				return err
			}
		}
		for i := range out.Entries {
			e := &out.Entries[i]
			e.RequestID = ""
			e.KeyName, e.Masked = labels[e.KeyID][0], labels[e.KeyID][1]
		}
		return nil
	})
	if err != nil {
		return Report{}, err
	}
	return out, nil
}
