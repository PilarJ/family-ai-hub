package mcpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/work"
)

// InvoiceSummarizer is implemented by the accounting adapter client.
type InvoiceSummarizer interface {
	Summary(ctx context.Context, asOf time.Time) (work.Summary, error)
}

// HasWorkAccess reports an explicit work grant. The profile alone is not enough:
// company data needs an identity that was assigned to it.
func HasWorkAccess(id *domain.Identity) bool {
	return slices.ContainsFunc(id.Access, func(a domain.Access) bool { return a.Space.Kind == domain.SpaceWork })
}

// ParseAsOf turns an optional YYYY-MM-DD into the day to summarise.
func ParseAsOf(s string, loc *time.Location) (time.Time, error) {
	if s == "" {
		return time.Now().In(loc), nil
	}
	day, err := time.ParseInLocation("2006-01-02", s, loc)
	if err != nil {
		return time.Time{}, domain.ErrInvalid.WithMessage(i18n.T("as_of musí být datum ve tvaru RRRR-MM-DD."))
	}
	return day, nil
}

func (a *api) workInvoices(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in struct {
		AsOf string `json:"as_of"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	if !HasWorkAccess(id) {
		return "", nil, domain.ErrForbidden
	}
	asOf, err := ParseAsOf(in.AsOf, a.cfg.Location)
	if err != nil {
		return "", nil, err
	}
	s, err := a.cfg.WorkInvoices.Summary(ctx, asOf)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, i18n.T("Faktury vystavené do %s (zdroj: %s):"), s.AsOf, s.Source)
	for _, c := range s.Currencies {
		fmt.Fprintf(&b, i18n.T("\n- %s: %s, počet %d"), c.Currency, c.Total, c.Count)
	}
	if len(s.Currencies) == 0 {
		b.WriteString(i18n.T(" žádné."))
	}
	s.Demo = s.Demo || a.cfg.Demo
	return b.String() + demoNote(s.Demo), s, nil
}
