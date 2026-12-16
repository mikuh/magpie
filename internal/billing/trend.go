package billing

import (
	"database/sql"
	"errors"
	"math"
	"time"
)

// TrendPoint is one Beijing calendar day or month with posted charges.
type TrendPoint struct {
	Date   string `json:"date"`
	Spent  string `json:"spent"`
	Calls  int64  `json:"calls"`
	Input  int64  `json:"input"`
	Output int64  `json:"output"`
}

type chargeSum struct {
	count, calls, input, output, spent int64
}

func (s chargeSum) point(date string) TrendPoint {
	return TrendPoint{Date: date, Spent: money(s.spent), Calls: s.calls, Input: s.input, Output: s.output}
}

func (s *chargeSum) add(day chargeSum) error {
	if day.count > math.MaxInt64-s.count || day.calls > math.MaxInt64-s.calls ||
		day.input > math.MaxInt64-s.input || day.output > math.MaxInt64-s.output || day.spent > math.MaxInt64-s.spent {
		return errors.New("billing report totals overflow")
	}
	s.count += day.count
	s.calls += day.calls
	s.input += day.input
	s.output += day.output
	s.spent += day.spent
	return nil
}

// Group by the local day number without converting microseconds to a
// floating-point timestamp. Both databases truncate integer division
// toward zero. The 16:00 UTC cutoff is +16h or -8h from UTC midnight,
// depending on the sign of the remainder for pre-epoch entries.
const chargeDays = `SELECT at/86400000000 + CASE
	WHEN at%86400000000 >= 57600000000 THEN 1
	WHEN at%86400000000 < -28800000000 THEN -1
	ELSE 0 END,
	count(*), count(key_id), sum(input), sum(output), sum(amount)
	FROM ledger WHERE `

// Only one row per matching day leaves the database. Derive the monthly
// series and the report totals from those rows, before applying the cursor.
func (out *Report) chargeTrends(tx *sql.Tx, where string, args []any) error {
	out.Daily, out.Monthly = []TrendPoint{}, []TrendPoint{}
	var total, month chargeSum
	var current string
	err := each(tx, chargeDays+where+" GROUP BY 1 ORDER BY 1", func(rows *sql.Rows) error {
		var day int64
		var d chargeSum
		if err := rows.Scan(&day, &d.count, &d.calls, &d.input, &d.output, &d.spent); err != nil {
			return err
		}
		date := time.Unix(day*86400, 0).UTC()
		if key := date.Format("2006-01"); key != current {
			if current != "" {
				out.Monthly = append(out.Monthly, month.point(current))
			}
			current, month = key, chargeSum{}
		}
		if err := total.add(d); err != nil {
			return err
		}
		if err := month.add(d); err != nil {
			return err
		}
		out.Daily = append(out.Daily, d.point(date.Format(time.DateOnly)))
		return nil
	}, args...)
	if err != nil {
		return err
	}
	if current != "" {
		out.Monthly = append(out.Monthly, month.point(current))
	}
	out.Totals = Totals{Count: total.count, Calls: total.calls, Input: total.input, Output: total.output, Spent: money(total.spent), Credited: "0"}
	return nil
}
