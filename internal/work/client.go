package work

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const maxResponseBytes = 64 << 10

// HTTPClient reads the overview from an adapter that follows
// config/work/adapter-contract.json.
type HTTPClient struct {
	base  string
	token string
	http  *http.Client
}

func NewHTTPClient(baseURL, token string) (*HTTPClient, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New(i18n.T("neplatná adresa firemního adaptéru"))
	}
	if token == "" {
		return nil, errors.New(i18n.T("chybí klíč firemního adaptéru"))
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil // accounting data must not pass through an environment proxy
	return &HTTPClient{
		base:  strings.TrimRight(baseURL, "/"),
		token: token,
		http: &http.Client{
			Transport: t,
			Timeout:   10 * time.Second,
			// The token must never follow a redirect.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

var (
	errUnreachable = domain.ErrUnavailable.WithMessage(i18n.T("Firemní adaptér není dostupný."))
	errBadResponse = domain.ErrUnavailable.WithMessage(i18n.T("Firemní adaptér vrátil neplatnou odpověď."))
)

// Summary returns the overview as of the calendar day of asOf in its location.
// Errors are safe to show: they carry neither the address nor the response.
func (c *HTTPClient) Summary(ctx context.Context, asOf time.Time) (Summary, error) {
	day := asOf.Format(dateLayout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/invoices/summary?as_of="+day, nil)
	if err != nil {
		return Summary{}, errUnreachable
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return Summary{}, errUnreachable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Summary{}, errBadResponse
	}
	if mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); mt != "application/json" {
		return Summary{}, errBadResponse
	}
	body := &io.LimitedReader{R: res.Body, N: maxResponseBytes + 1}
	var s Summary
	if err := decodeStrict(body, &s); err != nil || body.N <= 0 || s.validate(day) != nil {
		return Summary{}, errBadResponse
	}
	return s, nil
}
