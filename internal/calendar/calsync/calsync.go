// Package calsync keeps calendars of the Hub in step with calendars elsewhere:
// CalDAV (iCloud, Nextcloud), Google Calendar and read-only ICS subscriptions.
package calsync

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/i18n"
	"familyhub/internal/netguard"
)

// Providers.
const (
	CalDAV = "caldav"
	Google = "google"
	ICS    = "ics"
)

// Remote is a calendar offered by an account.
type Remote struct {
	Ref, Name string
	ReadOnly  bool
}

// Item is one event or series as the other side has it.
type Item struct {
	Href, ETag, Raw string
	Res             calendar.Resource
	Bad             bool // could not be read; it is left alone
}

// Delta is what a reading found.
type Delta struct {
	Items   []Item   // new and changed
	Deleted []string // said to be deleted by an incremental reading
	Full    bool     // Present lists everything there is
	Present []string
	Cursor  string
}

// Request asks for changes.
type Request struct {
	Ref, Cursor string
	Known       map[string]string // href -> etag the Hub already has
	From, To    time.Time
	// InRange are the known hrefs the Hub has inside the range: a listing that
	// is limited by dates has to say about each of them whether it still exists.
	InRange []string
}

// Provider is one connected account.
type Provider interface {
	Calendars(ctx context.Context) ([]Remote, error)
	Changes(ctx context.Context, q Request) (Delta, error)
	// Put creates (Href "") or replaces a resource; ETag is what must still be
	// there, Raw the text whose unknown parts are kept.
	Put(ctx context.Context, ref string, it Item) (Item, error)
	Delete(ctx context.Context, ref string, it Item) error
}

// written is what a confirmed request has left over there.
type written struct {
	item Item
	// whole: the resource is now as it was sent. Otherwise more has to follow.
	whole bool
}

// sendFunc makes one changing request. It returns nil where the answer confirms
// nothing to remember.
type sendFunc func(ctx context.Context) (*written, error)

// gate lets one changing request through, or refuses it, and remembers what it
// confirmed.
type gate func(ctx context.Context, send sendFunc) error

type gateKey struct{}

// changing is how a provider sends every request that changes something.
func changing(ctx context.Context, send sendFunc) error {
	if g, ok := ctx.Value(gateKey{}).(gate); ok {
		return g(ctx, send)
	}
	_, err := send(ctx)
	return err
}

// partial is a write of which only a part arrived; the item returned with it
// says what is there now.
type partial struct{ err error }

func (p *partial) Error() string { return p.err.Error() }
func (p *partial) Unwrap() error { return p.err }

// Failures a provider distinguishes. None of them means that anything was
// deleted.
var (
	ErrAuth          = errors.New("calsync: sign-in refused")
	ErrGone          = errors.New("calsync: calendar not found")
	ErrPrecondition  = errors.New("calsync: changed in the meantime")
	ErrCursorExpired = errors.New("calsync: sync position expired")
	ErrUnsupported   = errors.New("calsync: the event cannot be expressed there")
	ErrRemote        = errors.New("calsync: the server failed")
	ErrAnswer        = errors.New("calsync: unreadable answer")
	ErrEmpty         = errors.New("calsync: the calendar came back empty")
)

// errBusy puts a write off to the next run: a withdrawal is under way.
var errBusy = errors.New("calsync: rights are being taken away")

// Message explains a failure in Czech, without anything secret or personal.
func Message(err error) string {
	switch {
	case errors.Is(err, ErrAuth):
		return i18n.T("Služba odmítla přihlášení. Zkontrolujte heslo nebo přístup a případně účet připojte znovu.")
	case errors.Is(err, ErrGone):
		return i18n.T("Vybraný kalendář na serveru není nebo k němu účet ztratil přístup. V Hubu nic nemažeme.")
	case errors.Is(err, ErrAnswer):
		return i18n.T("Server odpověděl něčím, čemu Hub nerozumí.")
	case errors.Is(err, ErrEmpty):
		return i18n.T("Server vrátil prázdný kalendář. V Hubu nic nemažeme; pokud jste ho opravdu vyprázdnili, odpojte ho tady.")
	case errors.Is(err, ErrUnsupported):
		return i18n.T("Některou událost nelze v druhém kalendáři vyjádřit (například sudé a liché týdny).")
	case errors.Is(err, ErrPrecondition):
		return i18n.T("Událost se mezitím změnila na druhé straně, zkusíme to znovu.")
	case errors.Is(err, netguard.ErrInsecure), errors.Is(err, netguard.ErrBlocked):
		return i18n.T("Na tuhle adresu Hub nepřipojí. Server v domácí síti je potřeba při připojení označit.")
	case errors.Is(err, netguard.ErrResolve), errors.Is(err, netguard.ErrDial):
		return i18n.T("Server není dostupný. Zkusíme to později.")
	case errors.Is(err, netguard.ErrTooLarge):
		return i18n.T("Kalendář je větší, než Hub přečte.")
	}
	return i18n.T("Synchronizace se nezdařila, zkusíme to později.")
}

const (
	callTimeout = 45 * time.Second
	// A changing request is waited for by whoever takes a permission back, so it
	// gives up before the database gives up on that wait (statement_timeout 15 s)
	// and on the idle transaction that holds the locks (30 s).
	writeTimeout = 10 * time.Second
	maxBytes     = 30 << 20 // one run of one calendar
)

// client is the only way out: netguard, no redirects, bounded.
func client(origin string, private bool) *http.Client {
	policy := &netguard.Policy{}
	if private {
		if u, err := url.Parse(origin); err == nil {
			own := netguard.HostPort(u)
			policy.Allow = func(hostport string) bool { return hostport == own }
		}
	}
	return policy.Client(callTimeout, maxBytes)
}

// statusError turns an HTTP status into the failures above.
func statusError(status int) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ErrAuth
	case status == http.StatusNotFound:
		return ErrGone
	case status == http.StatusPreconditionFailed:
		return ErrPrecondition
	case status >= 300:
		return ErrRemote
	}
	return nil
}

func readAll(res *http.Response) ([]byte, error) {
	defer res.Body.Close()
	return io.ReadAll(res.Body)
}
