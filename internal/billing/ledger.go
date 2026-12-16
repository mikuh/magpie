package billing

import (
	"database/sql"
	"errors"
	"math"
	"time"
)

// Credit is idempotent across processes and restarts. A request ID may only
// be replayed for the same organization, amount and note.
func Credit(orgID, amount, requestID, note string) error {
	return CreditIn(defaultCurrency, orgID, amount, requestID, note)
}

func CreditIn(currency, orgID, amount, requestID, note string) error {
	if len(requestID) == 0 || len(requestID) > 128 || !validText(note, 256) {
		return ErrInvalid
	}
	for _, c := range requestID {
		if c < '!' || c > '~' {
			return ErrInvalid
		}
	}
	n, err := positive(amount, moneyPlaces)
	if err != nil {
		return err
	}
	return inCurrency(write, currency, func(tx *sql.Tx) error {
		// Claim the receipt before crediting. A concurrent duplicate
		// waits on the unique index and then compares the committed row.
		res, err := tx.Exec(`INSERT INTO ledger(id,at,org_id,kind,amount,request_id,note)
			SELECT $1,$2,id,'credit',$3,$4,$5 FROM orgs WHERE id=$6
			ON CONFLICT(request_id) DO NOTHING`, randomID("tx_", 16), time.Now().UnixMicro(), n, requestID, note, orgID)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			var priorOrg, priorNote string
			var priorAmount int64
			err := tx.QueryRow("SELECT org_id,amount,note FROM ledger WHERE request_id=$1", requestID).Scan(&priorOrg, &priorAmount, &priorNote)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if priorOrg != orgID || priorAmount != n || priorNote != note {
				return ErrConflict
			}
			return nil
		}
		err = updateOne(tx, "UPDATE orgs SET credited=credited+$1 WHERE id=$2 AND credited<=$3", n, orgID, math.MaxInt64-n)
		if errors.Is(err, ErrNotFound) {
			return ErrInvalid
		}
		return err
	})
}

// Reserve rechecks the key and its organization, then holds the estimated
// charge at the price in effect for this call. Input includes cache tokens.
func Reserve(keyID, model string, input, output int64) (string, error) {
	id := randomID("tx_", 16)
	err := transact(write, func(tx *sql.Tx) error {
		var orgID string
		var r rates
		var funds, held int64
		// Read both factors and the enabled key at one point in time,
		// including at PostgreSQL's READ COMMITTED isolation level.
		err := tx.QueryRow(`SELECT o.id,o.factor,o.credited-o.spent,o.held,
			coalesce(p.input,0),coalesce(p.output,0),coalesce(p.factor,0)
			FROM keys k JOIN orgs o ON o.id=k.org_id
			LEFT JOIN prices p ON p.model=$2 AND p.off=false
			WHERE k.id=$1 AND k.off=false AND o.off=false`, keyID, model).
			Scan(&orgID, &r.orgFactor, &funds, &held, &r.input, &r.output, &r.modelFactor)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if r.modelFactor == 0 {
			return ErrUnpriced
		}
		n, err := r.cost(input, output)
		if err != nil {
			return err
		}
		if funds < held || funds-held < n {
			return ErrFunds
		}
		// Recheck under the row's write lock. PostgreSQL can have
		// multiple gateways that all observed the same initial balance.
		if err := updateOne(tx, `UPDATE orgs SET held=held+$1 WHERE id=$2
			AND off=false AND credited-spent>=held AND credited-spent-held>=$3`, n, orgID, n); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrFunds
			}
			return err
		}
		_, err = tx.Exec(`INSERT INTO ledger(id,at,org_id,key_id,kind,amount,model,input,output,
				input_rate,output_rate,model_factor,org_factor)
			VALUES($1,$2,$3,$4,'hold',$5,$6,$7,$8,$9,$10,$11,$12)`,
			id, time.Now().UnixMicro(), orgID, keyID, n, model, input, output, r.input, r.output, r.modelFactor, r.orgFactor)
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Settle charges reported usage once, even if the price or key has changed.
// Any shortfall beyond the reservation remains payable before further use.
func Settle(id string, input, output int64) error {
	if input == 0 && output == 0 {
		return ErrInvalid
	}
	return finish(id, input, output, false)
}

// Release cancels an unused hold without counting a call.
func Release(id string) error { return finish(id, 0, 0, false) }

// Resolve lets an administrator reconcile a hold left open for at least
// 24 hours, for instance after a crash. Zero input and output release it.
func Resolve(id string, input, output int64) error {
	return finish(id, input, output, true)
}

func finish(id string, input, output int64, admin bool) error {
	if input < 0 || output < 0 {
		return ErrInvalid
	}
	target := "charge"
	if input == 0 && output == 0 {
		target = "released"
	}
	return transact(write, func(tx *sql.Tx) error {
		var r rates
		var orgID, keyID, kind string
		var held, at, in, out int64
		query := `SELECT org_id,key_id,kind,amount,at,input,output,input_rate,output_rate,model_factor,org_factor
			FROM ledger WHERE id=$1 AND kind<>'credit'`
		if usePostgres() {
			query += " FOR UPDATE"
		}
		err := tx.QueryRow(query, id).
			Scan(&orgID, &keyID, &kind, &held, &at, &in, &out, &r.input, &r.output, &r.modelFactor, &r.orgFactor)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if kind == target && in == input && out == output {
			return nil
		}
		if kind != "hold" || admin && time.Since(time.UnixMicro(at)) < 24*time.Hour {
			return ErrConflict
		}
		var n int64
		if target == "charge" {
			n, err = r.cost(input, output)
			if err != nil {
				return err
			}
		}
		// Acquire the organization before the key, as a portal key
		// edit does. Opposite lock orders could deadlock in PostgreSQL.
		if err := updateOne(tx, "UPDATE orgs SET held=held-$1, spent=spent+$2 WHERE id=$3", held, n, orgID); err != nil {
			return err
		}
		if target == "charge" {
			err = updateOne(tx, `UPDATE keys SET calls=calls+1, input=input+$1, output=output+$2, spent=spent+$3
				WHERE id=$4 AND org_id=$5`, input, output, n, keyID, orgID)
			if err != nil {
				return err
			}
		}
		return updateOne(tx, "UPDATE ledger SET kind=$1, at=$2, input=$3, output=$4, amount=$5 WHERE id=$6",
			target, time.Now().UnixMicro(), input, output, n, id)
	})
}
