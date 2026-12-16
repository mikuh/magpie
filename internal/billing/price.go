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
	Model       string `json:"model"`
	Alias       string `json:"alias"`
	Input       string `json:"input"`
	Output      string `json:"output"`
	CachedInput string `json:"cachedInput"`
	Reasoning   string `json:"reasoning"`
	Factor      string `json:"factor"`
	Off         bool   `json:"off"`
}

const (
	moneyPlaces  = 6
	factorPlaces = 4
)

// fixedPoint parses base-ten amounts without rounding away excess digits.
func fixedPoint(s string, places int) (int64, error) {
	if s == "" || len(s) > 32 {
		return 0, ErrInvalid
	}
	whole, frac, point := strings.Cut(s, ".")
	if point && frac == "" || len(frac) > places {
		return 0, ErrInvalid
	}
	v, err := strconv.ParseUint(whole+frac+strings.Repeat("0", places-len(frac)), 10, 63)
	if err != nil {
		return 0, ErrInvalid
	}
	return int64(v), nil
}

func positive(s string, places int) (int64, error) {
	v, err := fixedPoint(s, places)
	if err != nil || v == 0 {
		return 0, ErrInvalid
	}
	return v, nil
}

// A NULL rate follows the current base rate. A literal zero means free.
func optionalRate(s *string) (sql.NullInt64, error) {
	if s == nil || *s == "" {
		return sql.NullInt64{}, nil
	}
	v, err := fixedPoint(*s, moneyPlaces)
	return sql.NullInt64{Int64: v, Valid: err == nil}, err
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
	input, output, cachedInput, reasoning int64
	modelFactor, orgFactor                int64
}

type tokenCounts struct {
	input, output, cachedInput, reasoning int64
}

func (c tokenCounts) valid() bool {
	return c.cachedInput >= 0 && c.cachedInput <= c.input && c.reasoning >= 0 && c.reasoning <= c.output
}

// Neither the cache hit count nor the reasoning split is known before
// inference. Reserve the more expensive rate on each side of the call.
func (r rates) estimate(input, output int64) (int64, error) {
	r.input = max(r.input, r.cachedInput)
	r.output = max(r.output, r.reasoning)
	return r.cost(tokenCounts{input: input, output: output})
}

// cost rounds up once per call to a millionth of a currency unit. The
// intermediate products can exceed 64 bits even for a small final charge.
func (r rates) cost(c tokenCounts) (int64, error) {
	if !c.valid() || c == (tokenCounts{}) || r.cachedInput < 0 || r.reasoning < 0 {
		return 0, ErrInvalid
	}
	n := new(big.Int)
	add := func(tokens, rate int64) {
		if tokens > 0 {
			n.Add(n, new(big.Int).Mul(big.NewInt(tokens), big.NewInt(rate)))
		}
	}
	add(c.input-c.cachedInput, r.input)
	add(c.cachedInput, r.cachedInput)
	add(c.output-c.reasoning, r.output)
	add(c.reasoning, r.reasoning)
	n.Mul(n, big.NewInt(r.modelFactor))
	n.Mul(n, big.NewInt(r.orgFactor))
	const scale = 1_000_000 * 10_000 * 10_000 // per million and two fixed-point factors
	n.Add(n, big.NewInt(scale-1))
	n.Quo(n, big.NewInt(scale))
	// A fully cached prompt or a reasoning-only answer may be free.
	if !n.IsInt64() || n.Sign() < 0 {
		return 0, ErrInvalid
	}
	return n.Int64(), nil
}

func SetPrice(p Price) error {
	return SetPriceIn(defaultCurrency, p)
}

func SetPriceIn(currency string, p Price) error {
	return UpdatePriceIn(currency, PriceUpdate{
		Model: p.Model, Input: p.Input, Output: p.Output, Factor: p.Factor, Off: p.Off,
		Alias: &p.Alias, CachedInput: &p.CachedInput, Reasoning: &p.Reasoning,
	})
}

// An omitted extension field preserves its existing value on update.
// An explicit empty string removes it. Old clients can still edit prices.
type PriceUpdate struct {
	Model, Input, Output, Factor  string
	Off                           bool
	Alias, CachedInput, Reasoning *string
}

func UpdatePriceIn(currency string, p PriceUpdate) error {
	p.Model = strings.TrimSpace(p.Model)
	if p.Model == "" || len(p.Model) > 512 || !utf8.ValidString(p.Model) || strings.IndexFunc(p.Model, unicode.IsControl) >= 0 ||
		strings.HasPrefix(p.Model, "/") || strings.HasSuffix(p.Model, "/") {
		return ErrInvalid
	}
	var alias string
	if p.Alias != nil {
		alias = *p.Alias
		if alias != "" && !validAlias(alias) {
			return ErrInvalid
		}
	}
	cachedInput, err := optionalRate(p.CachedInput)
	if err != nil {
		return err
	}
	reasoning, err := optionalRate(p.Reasoning)
	if err != nil {
		return err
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
		if err := checkPriceNames(tx, p.Model, alias); err != nil {
			return err
		}
		statement := `INSERT INTO prices(model,input,output,factor,off,alias,cached_input,reasoning)
			VALUES($1,$2,$3,$4,$5,nullif($6,''),$7,$8)
			ON CONFLICT(model) DO UPDATE SET input=excluded.input, output=excluded.output,
				factor=excluded.factor, off=excluded.off`
		if p.Alias != nil {
			statement += ", alias=excluded.alias"
		}
		if p.CachedInput != nil {
			statement += ", cached_input=excluded.cached_input"
		}
		if p.Reasoning != nil {
			statement += ", reasoning=excluded.reasoning"
		}
		_, err := tx.Exec(statement, p.Model, in, out, f, p.Off, alias, cachedInput, reasoning)
		return err
	})
}

func ActiveModels() ([]string, error) {
	var models []string
	err := transact(read, func(tx *sql.Tx) error {
		var err error
		models, err = activeModels(tx)
		return err
	})
	return models, err
}

// The portal and /v1/models share the same enabled IDs and aliases.
// Read only their names within the caller's ledger snapshot.
func activeModels(tx *sql.Tx) ([]string, error) {
	has, _, err := priceColumns(tx)
	if err != nil {
		return nil, err
	}
	query := "SELECT model FROM prices WHERE off=false"
	if has {
		query += ` UNION ALL SELECT a.alias FROM prices a WHERE a.off=false AND a.alias IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM prices p WHERE p.model=a.alias)`
	}
	models := []string{}
	err = each(tx, query+" ORDER BY model", func(rows *sql.Rows) error {
		var model string
		if err := rows.Scan(&model); err != nil {
			return err
		}
		models = append(models, model)
		return nil
	})
	return models, err
}
