package work

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"familyhub/internal/i18n"
)

// Invoice is one record of the reference data set.
type Invoice struct {
	Number   string `json:"number"`
	IssuedOn string `json:"issued_on"`
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
	Status   string `json:"status"` // issued | paid | overdue | draft | cancelled
}

// Data is the reference data file (config/work/invoices.json).
type Data struct {
	Source   string    `json:"source"`
	Invoices []Invoice `json:"invoices"`
}

var counted = map[string]bool{"issued": true, "paid": true, "overdue": true, "draft": false, "cancelled": false}

// builtin is a copy of config/work/invoices.json, so that the container needs no
// mounted file. A test keeps the two identical.
//
//go:embed invoices.json
var builtin []byte

// LoadData reads and fully validates the data file, so a bad record stops the
// adapter at start instead of silently changing a total. An empty path means the
// built-in test data.
func LoadData(path string) (Data, error) {
	raw := builtin
	if path != "" {
		var err error
		if raw, err = os.ReadFile(path); err != nil {
			return Data{}, err
		}
	}
	var d Data
	if err := decodeStrict(bytes.NewReader(raw), &d); err != nil {
		return Data{}, fmt.Errorf(i18n.T("soubor s fakturami: %w"), err)
	}
	if d.Source == "" {
		return Data{}, errors.New(i18n.T("soubor s fakturami: chybí source"))
	}
	seen := map[string]bool{}
	for i, inv := range d.Invoices {
		_, known := counted[inv.Status]
		_, dateErr := time.Parse(dateLayout, inv.IssuedOn)
		_, amountErr := parseAmount(inv.Amount)
		if inv.Number == "" || seen[inv.Number] || !known || dateErr != nil || amountErr != nil || !currencyRe.MatchString(inv.Currency) {
			return Data{}, fmt.Errorf(i18n.T("soubor s fakturami: neplatný záznam č. %d"), i+1)
		}
		seen[inv.Number] = true
	}
	return d, nil
}

// Summarize totals the invoices issued on or before asOf (YYYY-MM-DD),
// without drafts and cancelled ones.
func (d Data) Summarize(asOf string) (Summary, error) {
	totals := map[string]int64{}
	counts := map[string]int{}
	for _, inv := range d.Invoices {
		// ISO dates order correctly as strings.
		if !counted[inv.Status] || inv.IssuedOn > asOf {
			continue
		}
		minor, err := parseAmount(inv.Amount)
		if err != nil {
			return Summary{}, err
		}
		sum := totals[inv.Currency]
		if (minor > 0 && sum > math.MaxInt64-minor) || (minor < 0 && sum < math.MinInt64-minor) {
			return Summary{}, errors.New(i18n.T("součet je mimo rozsah"))
		}
		totals[inv.Currency] = sum + minor
		counts[inv.Currency]++
	}
	s := Summary{AsOf: asOf, Source: d.Source, Demo: true, Currencies: []CurrencyTotal{}}
	for cur, sum := range totals {
		s.Currencies = append(s.Currencies, CurrencyTotal{cur, counts[cur], formatAmount(sum)})
	}
	slices.SortFunc(s.Currencies, func(a, b CurrencyTotal) int { return cmp.Compare(a.Currency, b.Currency) })
	return s, nil
}

// NewAdapter is the reference implementation of the adapter contract over test
// data. Its results are always marked as demo.
func NewAdapter(d Data, token string) (http.Handler, error) {
	if len(token) < 16 {
		return nil, errors.New(i18n.T("klíč adaptéru musí mít alespoň 16 znaků"))
	}
	want := sha256.Sum256([]byte(token))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /invoices/summary", func(w http.ResponseWriter, r *http.Request) {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(bearer))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		asOf := r.URL.Query().Get("as_of")
		if _, err := time.Parse(dateLayout, asOf); err != nil {
			http.Error(w, "as_of must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		s, err := d.Summarize(asOf)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(s)
	})
	return mux, nil
}

func decodeStrict(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New(i18n.T("za daty je další obsah"))
	}
	return nil
}
