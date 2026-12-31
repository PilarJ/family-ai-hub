// Package work is the company side of the hub: a read-only invoice overview
// obtained from an accounting adapter over HTTP. There is no write or payment
// operation anywhere. Money is handled as decimal strings and integer minor
// units, never as floating point.
package work

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"familyhub/internal/i18n"
)

const dateLayout = "2006-01-02"

// Summary is the overview of invoices issued on or before AsOf.
type Summary struct {
	AsOf       string          `json:"as_of"` // YYYY-MM-DD
	Currencies []CurrencyTotal `json:"currencies"`
	Source     string          `json:"source"`
	Demo       bool            `json:"demo"`
}

type CurrencyTotal struct {
	Currency string `json:"currency"`
	Count    int    `json:"count"`
	Total    string `json:"total"` // decimal string with two places
}

var (
	amountRe   = regexp.MustCompile(`^(-?)(0|[1-9][0-9]{0,14})(?:\.([0-9]{1,2}))?$`)
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
)

// parseAmount converts a decimal string to minor units (two decimal places,
// which covers CZK and EUR; currencies with other exponents are not supported).
func parseAmount(s string) (int64, error) {
	m := amountRe.FindStringSubmatch(s)
	if m == nil {
		return 0, errors.New(i18n.T("částka není desetinné číslo s nejvýše dvěma místy"))
	}
	frac := m[3] + strings.Repeat("0", 2-len(m[3]))
	minor, err := strconv.ParseInt(m[2]+frac, 10, 64)
	if err != nil {
		return 0, errors.New(i18n.T("částka je mimo rozsah"))
	}
	if m[1] == "-" {
		minor = -minor
	}
	return minor, nil
}

func formatAmount(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	return fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100)
}

// validate rejects anything that does not follow config/work/adapter-contract.json.
func (s Summary) validate(asOf string) error {
	if s.AsOf != asOf {
		return errors.New(i18n.T("odpověď je k jinému datu"))
	}
	if s.Source == "" || len(s.Source) > 200 {
		return errors.New(i18n.T("chybí zdroj dat"))
	}
	if s.Currencies == nil {
		return errors.New(i18n.T("chybí seznam měn"))
	}
	prev := ""
	for _, c := range s.Currencies {
		if !currencyRe.MatchString(c.Currency) || c.Currency <= prev {
			return errors.New(i18n.T("neplatná, opakovaná nebo neseřazená měna"))
		}
		prev = c.Currency
		if c.Count < 1 {
			return errors.New(i18n.T("neplatný počet"))
		}
		minor, err := parseAmount(c.Total)
		if err != nil || formatAmount(minor) != c.Total {
			return errors.New(i18n.T("neplatný součet"))
		}
	}
	return nil
}
