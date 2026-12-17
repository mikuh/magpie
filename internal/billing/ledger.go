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
	id, _, err := ReserveModel(keyID, model, input, output)
	return id, err
}

// ReserveModel returns the hold ID and the exact product to route. The
// product and its rates come from the same price row, even if an operator
// assigns the alias to a different model while this request is running.
func ReserveModel(keyID, model string, input, output int64) (string, string, error) {
	if archivedKey(keyID) {
		return "", "", ErrDenied
	}
	id := randomID("tx_", 16)
	var product string
	err := transact(write, func(tx *sql.Tx) error {
		aliases, detailed, err := priceColumns(tx)
		if err != nil {
			return err
		}
		match := "p.model=$2"
		if aliases {
			// An older writer could have inserted a model named like an
			// alias. Even a disabled direct price takes precedence.
			match = "(p.model=$2 OR (p.alias=$2 AND NOT EXISTS (SELECT 1 FROM prices WHERE model=$2)))"
		}
		extraRates := "coalesce(p.input,0),coalesce(p.output,0)"
		if detailed {
			extraRates = "coalesce(p.cached_input,p.input,0),coalesce(p.reasoning,p.output,0)"
		}
		var orgID string
		var r rates
		var funds, held int64
		// Read both factors and the enabled key at one point in time,
		// including at PostgreSQL's READ COMMITTED isolation level.
		err = tx.QueryRow(`SELECT o.id,o.factor,o.credited-o.spent,o.held,
			coalesce(p.model,''),coalesce(p.input,0),coalesce(p.output,0),coalesce(p.factor,0),`+extraRates+`
			FROM keys k JOIN orgs o ON o.id=k.org_id
			LEFT JOIN prices p ON `+match+` AND p.off=false
			WHERE k.id=$1 AND k.off=false AND o.off=false`, keyID, model).
			Scan(&orgID, &r.orgFactor, &funds, &held, &product, &r.input, &r.output, &r.modelFactor, &r.cachedInput, &r.reasoning)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if r.modelFactor == 0 {
			return ErrUnpriced
		}
		n, err := r.estimate(input, output)
		if err != nil {
			return err
		}
		if funds < held || funds-held < n {
			return ErrFunds
		}
		if err := holdFunds(tx, orgID, n); err != nil {
			return err
		}
		columns := "id,at,org_id,key_id,kind,amount,model,input,output,input_rate,output_rate,model_factor,org_factor"
		values := "$1,$2,$3,$4,'hold',$5,$6,$7,$8,$9,$10,$11,$12"
		args := []any{id, time.Now().UnixMicro(), orgID, keyID, n, product, input, output, r.input, r.output, r.modelFactor, r.orgFactor}
		if detailed {
			columns += ",cached_input_rate,reasoning_rate"
			values += ",$13,$14"
			args = append(args, r.cachedInput, r.reasoning)
		}
		_, err = tx.Exec("INSERT INTO ledger("+columns+") VALUES("+values+")", args...)
		return err
	})
	if err != nil {
		return "", "", err
	}
	return id, product, nil
}

// Check under the row's write lock. PostgreSQL can have multiple gateways
// reserving or extending holds against the same initial balance.
func holdFunds(tx *sql.Tx, orgID string, amount int64) error {
	err := updateOne(tx, `UPDATE orgs SET held=held+$1 WHERE id=$2
		AND off=false AND credited-spent>=held AND credited-spent-held>=$3`, amount, orgID, amount)
	if errors.Is(err, ErrNotFound) {
		return ErrFunds
	}
	return err
}

// Settle charges reported usage once, even if the price or key has changed.
// Any shortfall beyond the reservation remains payable before further use.
func Settle(id string, input, output int64) error {
	return SettleUsage(id, input, output, 0, 0)
}

// SettleUsage charges cachedInput as a subset of input and reasoning as a
// subset of output. Cache writes are part of the regular input.
func SettleUsage(id string, input, output, cachedInput, reasoning int64) error {
	if input == 0 && output == 0 {
		return ErrInvalid
	}
	return finish(id, input, output, &cachedInput, &reasoning, false)
}

// Release cancels an unused hold without counting a call.
func Release(id string) error { return finish(id, 0, 0, nil, nil, false) }

// Resolve lets an administrator reconcile a hold left open for at least
// 24 hours, for instance after a crash. Zero input and output release it.
func Resolve(id string, input, output int64) error {
	return ResolveUsage(id, input, output, nil, nil)
}

// ResolveUsage distinguishes an explicit zero from an unknown subset.
// Require the operator to supply every count that affects the charge.
func ResolveUsage(id string, input, output int64, cachedTokens, reasoningTokens *int64) error {
	return finish(id, input, output, cachedTokens, reasoningTokens, true)
}

type reservation struct {
	rates
	orgID, keyID, kind            string
	held, at, in, out             int64
	cachedTokens, reasoningTokens sql.NullInt64
	detailed                      bool
}

// Extension and settlement both lock the quoted ledger row before the
// organization. An extension cannot reopen a released or settled hold.
func withReservation(id string, fn func(*sql.Tx, reservation) error) error {
	return transact(write, func(tx *sql.Tx) error {
		_, detailed, err := priceColumns(tx)
		if err != nil {
			return err
		}
		extra := "input_rate,output_rate,NULL,NULL"
		if detailed {
			extra = `coalesce(cached_input_rate,input_rate),coalesce(reasoning_rate,output_rate),
				cached_tokens,reasoning_tokens`
		}
		r := reservation{detailed: detailed}
		// Imported statements can record a final amount without a quote.
		// They never represent reservations or retryable settlements.
		query := `SELECT org_id,key_id,kind,amount,at,input,output,input_rate,output_rate,model_factor,org_factor,` + extra + `
			FROM ledger WHERE id=$1 AND kind<>'credit'
			AND input_rate IS NOT NULL AND output_rate IS NOT NULL
			AND model_factor IS NOT NULL AND org_factor IS NOT NULL`
		if usePostgres() {
			query += " FOR UPDATE"
		}
		err = tx.QueryRow(query, id).
			Scan(&r.orgID, &r.keyID, &r.kind, &r.held, &r.at, &r.in, &r.out, &r.input, &r.output,
				&r.modelFactor, &r.orgFactor, &r.cachedInput, &r.reasoning, &r.cachedTokens, &r.reasoningTokens)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return fn(tx, r)
	})
}

func finish(id string, input, output int64, cachedTokens, reasoningTokens *int64, admin bool) error {
	counts := tokenCounts{input: input, output: output}
	if cachedTokens != nil {
		counts.cachedInput = *cachedTokens
	}
	if reasoningTokens != nil {
		counts.reasoning = *reasoningTokens
	}
	if !counts.valid() {
		return ErrInvalid
	}
	target := "charge"
	if counts == (tokenCounts{}) {
		target = "released"
	}
	return withReservation(id, func(tx *sql.Tx, r reservation) error {
		if admin && r.kind == "hold" && time.Since(time.UnixMicro(r.at)) < 24*time.Hour {
			return ErrConflict
		}
		// The hold freezes the rates. A price edit while the call was in
		// flight does not change which subsets the operator must confirm.
		if admin && ((input > 0 && r.cachedInput != r.input && cachedTokens == nil) ||
			(output > 0 && r.reasoning != r.output && reasoningTokens == nil)) {
			return ErrInvalid
		}
		// Charges posted before the schema upgrade only stored totals.
		// Compare all recorded counts on a retry, including explicit zeros.
		if r.kind == target && r.in == counts.input && r.out == counts.output &&
			(!r.cachedTokens.Valid || r.cachedTokens.Int64 == counts.cachedInput) &&
			(!r.reasoningTokens.Valid || r.reasoningTokens.Int64 == counts.reasoning) {
			return nil
		}
		if r.kind != "hold" {
			return ErrConflict
		}
		var n int64
		if target == "charge" {
			var err error
			n, err = r.cost(counts)
			if err != nil {
				return err
			}
		}
		// Acquire the organization before the key, as a portal key
		// edit does. Opposite lock orders could deadlock in PostgreSQL.
		if err := updateOne(tx, "UPDATE orgs SET held=held-$1, spent=spent+$2 WHERE id=$3", r.held, n, r.orgID); err != nil {
			return err
		}
		if target == "charge" {
			err := updateOne(tx, `UPDATE keys SET calls=calls+1, input=input+$1, output=output+$2, spent=spent+$3
				WHERE id=$4 AND org_id=$5`, counts.input, counts.output, n, r.keyID, r.orgID)
			if err != nil {
				return err
			}
		}
		update := "UPDATE ledger SET kind=$1, at=$2, input=$3, output=$4, amount=$5"
		args := []any{target, time.Now().UnixMicro(), counts.input, counts.output, n, id}
		if r.detailed && target == "charge" {
			update += ", cached_tokens=$7, reasoning_tokens=$8"
			args = append(args, counts.cachedInput, counts.reasoning)
		}
		return updateOne(tx, update+" WHERE id=$6", args...)
	})
}
