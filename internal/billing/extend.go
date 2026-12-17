package billing

import "database/sql"

// ExtendReservation covers a larger prompt or reply before forwarding.
// Keep both estimates monotone across attempts and round the whole quote
// once. A failed extension leaves the prior hold for the caller to release.
func ExtendReservation(id string, input, output int64) error {
	if input < 0 || output < 0 {
		return ErrInvalid
	}
	return withReservation(id, func(tx *sql.Tx, r reservation) error {
		if r.kind != "hold" {
			return ErrConflict
		}
		in, out := max(r.in, input), max(r.out, output)
		if in == r.in && out == r.out {
			return nil
		}
		amount, err := r.estimate(in, out)
		if err != nil {
			return err
		}
		if amount < r.held {
			return ErrConflict
		}
		if amount > r.held {
			if err := holdFunds(tx, r.orgID, amount-r.held); err != nil {
				return err
			}
		}
		return updateOne(tx, `UPDATE ledger SET amount=$1,input=$2,output=$3
			WHERE id=$4 AND kind='hold'`, amount, in, out, id)
	})
}
