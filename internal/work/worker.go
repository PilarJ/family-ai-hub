package work

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/worker"
)

// Summarizer reads the invoice overview; HTTPClient implements it.
type Summarizer interface {
	Summary(ctx context.Context, asOf time.Time) (Summary, error)
}

// Handler runs the one kind of company task, the invoice overview of a day. It
// only reads.
func Handler(source Summarizer) worker.Handler {
	failed := func(code, message string) domain.WorkResult {
		return domain.WorkResult{Outcome: domain.OutcomeFailed, ErrorCode: code, ErrorMessage: message}
	}
	return func(ctx context.Context, a *domain.Assignment, _ worker.Reporter) domain.WorkResult {
		if a.Type != domain.TaskWorkInvoices || a.Operation != domain.OpPropose {
			return failed("unsupported_task", i18n.T("Firemní worker tento úkol neumí."))
		}
		asOf, err := time.Parse(dateLayout, a.Instruction)
		if err != nil {
			return failed("invalid_request", i18n.T("Zadáním je datum ve tvaru RRRR-MM-DD."))
		}
		s, err := source.Summary(ctx, asOf)
		if err != nil {
			// No outcome: the lease lapses and the Hub retries a limited
			// number of times before it gives the task up.
			return domain.WorkResult{}
		}
		out, err := json.Marshal(s)
		if err != nil {
			return failed("internal", i18n.T("Zpracování selhalo."))
		}
		var b strings.Builder
		fmt.Fprintf(&b, i18n.T("Faktury vystavené do %s (zdroj: %s):"), s.AsOf, s.Source)
		for _, c := range s.Currencies {
			fmt.Fprintf(&b, i18n.T(" %s %s, počet %d;"), c.Currency, c.Total, c.Count)
		}
		if len(s.Currencies) == 0 {
			b.WriteString(i18n.T(" žádné."))
		}
		return domain.WorkResult{Outcome: domain.OutcomeCompleted, Summary: b.String(), Output: out, Demo: s.Demo}
	}
}
