package billing

import (
	"database/sql"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Price uses the ledger currency per million tokens. Model is an exact product ID.
type Price struct {
	Model  string `json:"model"`
	Input  string `json:"input"`
	Output string `json:"output"`
	Factor string `json:"factor"`
	Off    bool   `json:"off"`
}

const (
	moneyPlaces  = 6
	factorPlaces = 4
)

// positive parses base-ten fixed point without rounding away excess digits.
func positive(s string, places int) (int64, error) {
	if len(s) > 32 {
		return 0, ErrInvalid
	}
	whole, frac, point := strings.Cut(s, ".")
	if point && frac == "" || len(frac) > places {
		return 0, ErrInvalid
	}
	v, err := strconv.ParseUint(whole+frac+strings.Repeat("0", places-len(frac)), 10, 63)
	if err != nil || v == 0 {
		return 0, ErrInvalid
	}
	return int64(v), nil
}

func factor(s string) (int64, error) {
	if s == "" {
		s = "1"
	}
	return positive(s, factorPlaces)
}

func decimal(v int64, places int) string {
	s := strconv.FormatInt(v, 10)
	if len(s) <= places {
		s = strings.Repeat("0", places+1-len(s)) + s
	}
	i := len(s) - places
	return strings.TrimRight(strings.TrimRight(s[:i]+"."+s[i:], "0"), ".")
}

func money(v int64) string { return decimal(v, moneyPlaces) }

type rates struct {
	input, output, modelFactor, orgFactor int64
}

// cost rounds up once per call to a millionth of a currency unit. The
// intermediate products can exceed 64 bits even for a small final charge.
func (r rates) cost(input, output int64) (int64, error) {
	if input < 0 || output < 0 || input == 0 && output == 0 {
		return 0, ErrInvalid
	}
	n := new(big.Int).Mul(big.NewInt(input), big.NewInt(r.input))
	n.Add(n, new(big.Int).Mul(big.NewInt(output), big.NewInt(r.output)))
	n.Mul(n, big.NewInt(r.modelFactor))
	n.Mul(n, big.NewInt(r.orgFactor))
	const scale = 1_000_000 * 10_000 * 10_000 // per million and two fixed-point factors
	n.Add(n, big.NewInt(scale-1))
	n.Quo(n, big.NewInt(scale))
	if !n.IsInt64() || n.Sign() <= 0 {
		return 0, ErrInvalid
	}
	return n.Int64(), nil
}

func SetPrice(p Price) error {
	return SetPriceIn(defaultCurrency, p)
}

func SetPriceIn(currency string, p Price) error {
	p.Model = strings.TrimSpace(p.Model)
	if p.Model == "" || len(p.Model) > 512 || !utf8.ValidString(p.Model) || strings.IndexFunc(p.Model, unicode.IsControl) >= 0 {
		return ErrInvalid
	}
	in, err := positive(p.Input, moneyPlaces)
	if err != nil {
		return err
	}
	out, err := positive(p.Output, moneyPlaces)
	if err != nil {
		return err
	}
	f, err := factor(p.Factor)
	if err != nil {
		return err
	}
	return inCurrency(create, currency, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO prices(model,input,output,factor,off) VALUES($1,$2,$3,$4,$5)
			ON CONFLICT(model) DO UPDATE SET input=excluded.input, output=excluded.output,
				factor=excluded.factor, off=excluded.off`, p.Model, in, out, f, p.Off)
		return err
	})
}

func ActiveModels() ([]string, error) {
	models := []string{}
	err := transact(read, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT model FROM prices WHERE off=false ORDER BY model")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var model string
			if err := rows.Scan(&model); err != nil {
				return err
			}
			models = append(models, model)
		}
		return rows.Err()
	})
	return models, err
}
