package calsync

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/netguard"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Service runs the connections of one Hub.
type Service struct{ Runner *ops.Runner }

const (
	leaseFor = 10 * time.Minute
	retry    = 30 * time.Minute // after a failure
	fullAge  = 24 * time.Hour
)

// every is how often a calendar is read when nothing has changed in the Hub. A
// subscription is downloaded whole each time.
func every(provider string) time.Duration {
	if provider == ICS {
		return 15 * time.Minute
	}
	return 5 * time.Minute
}

// secret is what an account needs to sign in; it is stored sealed.
type secret struct {
	URL          string `json:"url,omitempty"`
	User         string `json:"user,omitempty"`
	Password     string `json:"password,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	Refresh      string `json:"refresh,omitempty"`
}

// Account is a connection without its secret.
type Account struct {
	ID, Provider, Name string
	AllowPrivate       bool
	Ready              bool   // signed in
	Of                 string // whose it is, when not the caller's own
}

// Binding is one chosen calendar.
type Binding struct {
	ID, AccountID, CalendarID, Calendar, Provider, Account, RemoteName string
	Ref                                                                string // of the remote calendar
	Visibility, Person                                                 string // who sees it in the Hub, whose it is
	Default                                                            bool
	Write                                                              bool
	PastDays, FutureDays, Conflicts                                    int
	LastSuccess                                                        *time.Time
	LastChange, LastError                                              string
}

var (
	errForbidden = domain.ErrForbidden.WithMessage(i18n.T("Kalendáře si připojují jen dospělí členové domácnosti, každý svůj účet."))
	errPrivate   = domain.ErrForbidden.WithMessage(i18n.T("Server v domácí síti může připojit jen vlastník Hubu."))
)

// MayConnect tells who may connect an account: grown-up people, never a child,
// a shared device or a service.
func MayConnect(id *domain.Identity) bool {
	return id != nil && id.Principal.Kind == "human" && id.Principal.Profile == domain.ProfileAdult
}

// member is the gate of every change of connections: a grown-up in person, with
// the calendar module on. Whose the account is, is asked by mine.
func (s Service) member(ctx context.Context, id *domain.Identity, action string, fn func(c *ops.Call) error) error {
	return s.gated(ctx, id, action, ops.Change, fn)
}

// removing is member for a change that may delete events.
func (s Service) removing(ctx context.Context, id *domain.Identity, action string, fn func(c *ops.Call) error) error {
	return s.gated(ctx, id, action, ops.Narrow, fn)
}

func (s Service) gated(ctx context.Context, id *domain.Identity, action string, kind ops.Kind, fn func(c *ops.Call) error) error {
	if !MayConnect(id) {
		return errForbidden
	}
	return s.Runner.Within(ctx, id, "calendar_list", action, kind, func(c *ops.Call) error {
		if !MayConnect(c.ID) { // as it is now
			return errForbidden
		}
		return fn(c)
	})
}

// mine refuses an account of somebody else as if it were not there; the owner of
// the installation manages all of them.
func mine(ctx context.Context, c *ops.Call, account string) error {
	return owned(ctx, c, account, `SELECT owner_id::text FROM cal_accounts WHERE id=$1`)
}

// mineBound is mine for one chosen calendar.
func mineBound(ctx context.Context, c *ops.Call, binding string) error {
	return owned(ctx, c, binding, `SELECT a.owner_id::text FROM cal_bindings b JOIN cal_accounts a ON a.id=b.account_id WHERE b.id=$1`)
}

func owned(ctx context.Context, c *ops.Call, id, query string) error {
	if !core.ValidID(id) {
		return domain.ErrNotFound
	}
	var owner string
	err := c.Tx.QueryRow(ctx, query, id).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && owner != c.ID.Principal.ID && !c.ID.Principal.IsOwner {
		return domain.ErrNotFound
	}
	return err
}

func (s Service) seal(account string, v secret) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(s.Runner.Env.FilesKey) != 32 {
		return nil, domain.ErrUnavailable.WithMessage(i18n.T("Na tomto Hubu není klíč k šifrování údajů."))
	}
	return core.Seal(s.Runner.Env.FilesKey, raw, "cal_account/"+account)
}

// NewAccount is what a person fills in. A Google account without a client of its
// own uses the one the owner of the Hub has entered.
type NewAccount struct {
	Provider, Name, URL, User, Password, ClientID, ClientSecret string
	AllowPrivate                                                bool
	RequestID                                                   string // of the form
}

// Connect stores an account. For Google it is not ready until SignIn.
func (s Service) Connect(ctx context.Context, id *domain.Identity, in NewAccount) (string, error) {
	sec := secret{}
	name := strings.TrimSpace(in.Name)
	invalid := func(msg string) error { return domain.ErrInvalid.WithMessage(msg) }
	switch in.Provider {
	case CalDAV, ICS:
		u, err := netguard.ParseURL(feedURL(in.URL))
		if err != nil {
			return "", invalid(i18n.T("Zadejte platnou adresu serveru (https://…)."))
		}
		if u.Scheme != "https" && !in.AllowPrivate {
			return "", invalid(i18n.T("Bez šifrování (http) jde jen server v domácí síti, a ten je potřeba označit."))
		}
		sec.URL = u.String()
		if in.Provider == CalDAV {
			sec.User, sec.Password = strings.TrimSpace(in.User), in.Password
			if sec.User == "" || sec.Password == "" {
				return "", invalid(i18n.T("Vyplňte jméno a heslo (u iCloudu heslo pro konkrétní aplikaci)."))
			}
		}
		if name == "" {
			name = u.Hostname()
		}
	case Google:
		sec.ClientID, sec.ClientSecret = strings.TrimSpace(in.ClientID), strings.TrimSpace(in.ClientSecret)
		if (sec.ClientID == "") != (sec.ClientSecret == "") {
			return "", invalid(i18n.T("Vyplňte Client ID a Client secret z Google Cloud Console."))
		}
		if name == "" {
			name = "Google"
		}
		in.AllowPrivate = false
	default:
		return "", invalid(i18n.T("Neznámý druh připojení."))
	}
	var account string
	err := s.member(ctx, id, "calendar.account.add", func(c *ops.Call) error {
		if in.AllowPrivate && !c.ID.Principal.IsOwner {
			return errPrivate
		}
		if in.Provider == Google && sec.ClientID == "" {
			var err error
			if sec.ClientID, sec.ClientSecret, err = s.sharedClient(ctx, c); err != nil {
				return err
			}
			if sec.ClientID == "" {
				return errNoClient
			}
		}
		// The same form sent again names the same account.
		if err := c.Tx.QueryRow(ctx, `SELECT CASE WHEN $2='' THEN gen_random_uuid() ELSE md5('calsync.account.'||$1||'.'||$2)::uuid END::text`,
			id.Principal.ID, in.RequestID).Scan(&account); err != nil {
			return err
		}
		sealed, err := s.seal(account, sec)
		if err != nil {
			return err
		}
		_, err = c.Tx.Exec(ctx, `INSERT INTO cal_accounts(id,owner_id,provider,name,secret,allow_private,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (id) DO NOTHING`,
			account, id.Principal.ID, in.Provider, name, sealed, in.AllowPrivate, c.Now)
		return err
	})
	return account, err
}

var errNoClient = domain.ErrInvalid.WithMessage(i18n.T("Vyplňte Client ID a Client secret z Google Cloud Console."))

// sharedClient is the OAuth client the owner of the installation entered last;
// empty when there is none. It is never shown to anybody.
func (s Service) sharedClient(ctx context.Context, c *ops.Call) (id, key string, err error) {
	var account string
	err = c.Tx.QueryRow(ctx, `SELECT a.id::text FROM cal_accounts a JOIN principals p ON p.id=a.owner_id
		WHERE a.provider=$1 AND p.is_owner AND p.status='active' ORDER BY a.created_at DESC, a.id LIMIT 1`, Google).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	_, sec, _, err := s.open(ctx, c.Tx, account)
	return sec.ClientID, sec.ClientSecret, err
}

// HasGoogleClient tells whether signing in to Google needs no client.
func (s Service) HasGoogleClient(ctx context.Context, id *domain.Identity) (has bool, err error) {
	err = s.member(ctx, id, "", func(c *ops.Call) error {
		client, _, err := s.sharedClient(ctx, c)
		has = client != ""
		return err
	})
	return has, err
}

// The write lock of a binding: every request that changes something there is
// sent while holding it shared, and whoever changes the connection holds it
// alone first. So such a change waits for at most one request under way (bounded
// by writeTimeout), and after it none starts. Changes of rights and modules do
// the same through db.LockWithdrawals. A claim takes it alone too, so no run
// takes a binding over while a write is under way. The cast gives every way of
// writing the id the same key.
const writeKey = `hashtextextended('calsync.write.'||$1::uuid::text,0)`

func lockWrites(ctx context.Context, tx pgx.Tx, binding string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(`+writeKey+`)`, binding)
	return err
}

// replaceSecret stores changed sign-in data. A run under way has the old ones:
// it loses its lease, so it sends nothing more and its late outcome is not
// kept. The calendars run again at once.
func (s Service) replaceSecret(ctx context.Context, c *ops.Call, account string, sec secret) error {
	bindings, err := bindingsOf(ctx, c, account)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if err := lockWrites(ctx, c.Tx, b); err != nil {
			return err
		}
	}
	sealed, err := s.seal(account, sec)
	if err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE cal_accounts SET secret=$2 WHERE id=$1`, account, sealed); err != nil {
		return err
	}
	_, err = c.Tx.Exec(ctx, `UPDATE cal_bindings SET lease=NULL, lease_until=NULL, next_run=$2 WHERE account_id=$1`, account, c.Now)
	return err
}

func bindingsOf(ctx context.Context, c *ops.Call, account string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT id::text FROM cal_bindings WHERE account_id=$1 ORDER BY id`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Remove forgets an account. The events stay in the Hub and can be edited.
func (s Service) Remove(ctx context.Context, id *domain.Identity, account string) error {
	return s.member(ctx, id, "calendar.account.remove", func(c *ops.Call) error {
		if err := mine(ctx, c, account); err != nil {
			return err
		}
		bindings, err := bindingsOf(ctx, c, account)
		if err != nil {
			return err
		}
		for _, b := range bindings {
			if err := lockWrites(ctx, c.Tx, b); err != nil {
				return err
			}
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE calendars SET read_only=false, default_for=NULL WHERE object_id IN
			(SELECT calendar_id FROM cal_bindings WHERE account_id=$1)`, account); err != nil {
			return err
		}
		_, err = c.Tx.Exec(ctx, `DELETE FROM cal_accounts WHERE id=$1`, account)
		return err
	})
}

// openMine is open for the person the account belongs to.
func (s Service) openMine(ctx context.Context, c *ops.Call, account string) (a Account, sec secret, err error) {
	if err = mine(ctx, c, account); err != nil {
		return a, sec, err
	}
	a, sec, _, err = s.open(ctx, c.Tx, account)
	return a, sec, err
}

// open reads an account with its secret; it never leaves this package.
func (s Service) open(ctx context.Context, tx pgx.Tx, account string) (a Account, sec secret, ownerID string, err error) {
	var sealed []byte
	// A server in the home network stays a matter of the owner of the installation.
	err = tx.QueryRow(ctx, `SELECT a.id::text, provider, a.name, allow_private AND p.is_owner, secret, owner_id::text
		FROM cal_accounts a JOIN principals p ON p.id=a.owner_id WHERE a.id=$1`, account).
		Scan(&a.ID, &a.Provider, &a.Name, &a.AllowPrivate, &sealed, &ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, sec, "", domain.ErrNotFound
	}
	if err != nil {
		return a, sec, "", err
	}
	raw, err := core.Unseal(s.Runner.Env.FilesKey, sealed, "cal_account/"+a.ID)
	if err != nil {
		return a, sec, "", domain.ErrUnavailable.WithMessage(i18n.T("Uložené přihlašovací údaje nejde přečíst. Připojte účet znovu."))
	}
	a.Ready = a.Provider != Google
	if err := json.Unmarshal(raw, &sec); err != nil {
		return a, sec, "", err
	}
	a.Ready = a.Ready || sec.Refresh != ""
	return a, sec, ownerID, nil
}

func (s Service) provider(a Account, sec secret) (Provider, error) {
	switch a.Provider {
	case CalDAV:
		u, err := url.Parse(sec.URL)
		if err != nil {
			return nil, ErrAnswer
		}
		return &caldav{http: client(sec.URL, a.AllowPrivate), server: u, user: sec.User, password: sec.Password,
			household: s.Runner.Env.Location, now: s.Runner.Env.Now}, nil
	case ICS:
		return &icsFeed{http: client(sec.URL, a.AllowPrivate), address: sec.URL, household: s.Runner.Env.Location}, nil
	case Google:
		if sec.Refresh == "" {
			return nil, ErrAuth
		}
		return &google{http: client(GoogleAPI, strings.HasPrefix(GoogleAPI, "http://")), secret: sec, household: s.Runner.Env.Location}, nil
	}
	return nil, ErrUnsupported
}

// SetPassword replaces the password of a CalDAV account, for instance after it
// was revoked at the service. Address, user and chosen calendars stay.
func (s Service) SetPassword(ctx context.Context, id *domain.Identity, account, password string) error {
	if password == "" {
		return domain.ErrInvalid.WithMessage(i18n.T("Vyplňte nové heslo."))
	}
	return s.member(ctx, id, "calendar.account.password", func(c *ops.Call) error {
		a, sec, err := s.openMine(ctx, c, account)
		if err != nil {
			return err
		}
		if a.Provider != CalDAV {
			return domain.ErrInvalid.WithMessage(i18n.T("Heslo se mění jen u účtu CalDAV."))
		}
		sec.Password = password
		return s.replaceSecret(ctx, c, a.ID, sec) // the id the secret is bound to
	})
}

// AuthURL is where the person signs in to Google.
func (s Service) AuthURL(ctx context.Context, id *domain.Identity, account, redirect, state string) (string, error) {
	var sec secret
	err := s.member(ctx, id, "", func(c *ops.Call) (err error) {
		_, sec, err = s.openMine(ctx, c, account)
		return err
	})
	if err != nil {
		return "", err
	}
	return GoogleAuth + "?" + url.Values{"client_id": {sec.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {googleScope}, "access_type": {"offline"}, "prompt": {"consent"}, "state": {state}}.Encode(), nil
}

// SignIn finishes the Google sign-in with the code the browser brought back.
func (s Service) SignIn(ctx context.Context, id *domain.Identity, account, code, redirect string) error {
	var a Account
	var sec secret
	if err := s.member(ctx, id, "", func(c *ops.Call) (err error) {
		a, sec, err = s.openMine(ctx, c, account)
		return err
	}); err != nil {
		return err
	}
	hc := client(GoogleToken, strings.HasPrefix(GoogleToken, "http://"))
	defer hc.CloseIdleConnections()
	_, refresh, err := googleTokenCall(ctx, hc, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "client_id": {sec.ClientID}, "client_secret": {sec.ClientSecret}})
	if err != nil {
		return domain.ErrUnavailable.WithMessage(Message(err))
	}
	if refresh == "" {
		return domain.ErrUnavailable.WithMessage(i18n.T("Google nevydal trvalý přístup. Zkuste přihlášení znovu."))
	}
	sec.Refresh = refresh
	return s.member(ctx, id, "calendar.account.signin", func(c *ops.Call) error {
		if err := mine(ctx, c, a.ID); err != nil { // the sign-in took a while
			return err
		}
		return s.replaceSecret(ctx, c, a.ID, sec)
	})
}

// Remotes lists the calendars the account offers. The network call runs outside
// any transaction.
func (s Service) Remotes(ctx context.Context, id *domain.Identity, account string) (Account, []Remote, error) {
	var a Account
	var sec secret
	if err := s.member(ctx, id, "", func(c *ops.Call) (err error) {
		a, sec, err = s.openMine(ctx, c, account)
		return err
	}); err != nil {
		return a, nil, err
	}
	if !a.Ready {
		return a, nil, nil
	}
	p, err := s.provider(a, sec)
	if err != nil {
		return a, nil, domain.ErrUnavailable.WithMessage(Message(err))
	}
	list, err := p.Calendars(ctx)
	if err != nil {
		return a, nil, domain.ErrUnavailable.WithMessage(Message(err))
	}
	return a, list, nil
}

// Choice is what a person says about one offered calendar.
type Choice struct {
	Remote Remote
	Space  string // who will see it
	Person string // whose it is; empty = common
	Write  bool
}

// ChooseAll connects several calendars of an account, all or none. Where writing
// is allowed from the start, the first run still reads before it writes. The
// Remotes are those the account has just offered, not what a form says.
func (s Service) ChooseAll(ctx context.Context, id *domain.Identity, account string, list []Choice, past, future int) error {
	if past < 0 || past > 3650 || future < 1 || future > 3650 {
		return domain.ErrInvalid.WithMessage(i18n.T("Rozsah je nejvýš deset let zpět a dopředu."))
	}
	return s.member(ctx, id, "calendar.binding.add", func(c *ops.Call) error {
		if err := mine(ctx, c, account); err != nil {
			return err
		}
		var made []calendar.Calendar
		for _, x := range list {
			cal, err := s.choose(ctx, c, account, x, past, future)
			if err != nil {
				return err
			}
			made = append(made, cal)
		}
		// New events go to the first common one, unless their space has a
		// connected default already.
		for i, cal := range made {
			if list[i].Write && list[i].Person == "" {
				if err := calendar.DefaultIfNone(ctx, c, cal); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s Service) choose(ctx context.Context, c *ops.Call, account string, x Choice, past, future int) (calendar.Calendar, error) {
	var cal calendar.Calendar
	var have, feed bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cal_bindings WHERE account_id=$1 AND remote_ref=$2), provider=$3
		FROM cal_accounts WHERE id=$1`, account, x.Remote.Ref, ICS).Scan(&have, &feed); err != nil {
		return cal, err
	}
	if have {
		return cal, domain.ErrStateConflict.WithMessage(i18n.T("Tento kalendář už je připojený."))
	}
	if x.Write && (feed || x.Remote.ReadOnly) {
		return cal, domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T("Do kalendáře „%s“ tento účet zapisovat nesmí, zvolte jen čtení."), x.Remote.Name))
	}
	cal, err := calendar.NewCalendar(ctx, c, x.Remote.Name, x.Space, "", false)
	if err != nil {
		return cal, err
	}
	if err := calendar.SetReadOnly(ctx, c, cal.ID, !x.Write); err != nil {
		return cal, err
	}
	if err := calendar.SetPerson(ctx, c, cal, x.Person); err != nil {
		return cal, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO cal_bindings(id,account_id,calendar_id,remote_ref,remote_name,past_days,future_days,may_write)
		VALUES(gen_random_uuid(),$1,$2,$3,$4,$5,$6,$7)`, account, cal.ID, x.Remote.Ref, x.Remote.Name, past, future, x.Write); err != nil {
		return cal, err
	}
	return calendar.GetCalendar(ctx, c, cal.ID)
}

// SetWrite allows or stops writing back; reading is always the start.
func (s Service) SetWrite(ctx context.Context, id *domain.Identity, binding string, write bool) error {
	return s.member(ctx, id, "calendar.binding.write", func(c *ops.Call) error {
		if err := mineBound(ctx, c, binding); err != nil {
			return err
		}
		if err := lockWrites(ctx, c.Tx, binding); err != nil {
			return err
		}
		var calendarID, provider string
		err := c.Tx.QueryRow(ctx, `UPDATE cal_bindings b SET may_write=$2, next_run=NULL FROM cal_accounts a
			WHERE b.id=$1 AND a.id=b.account_id RETURNING b.calendar_id::text, a.provider`, binding, write).Scan(&calendarID, &provider)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		if write && provider == ICS {
			return domain.ErrInvalid.WithMessage(i18n.T("Odběr ICS je jen ke čtení."))
		}
		return calendar.SetReadOnly(ctx, c, calendarID, !write)
	})
}

// Unbind stops synchronising one calendar; its events stay.
func (s Service) Unbind(ctx context.Context, id *domain.Identity, binding string) error {
	return s.member(ctx, id, "calendar.binding.remove", func(c *ops.Call) error {
		if err := mineBound(ctx, c, binding); err != nil {
			return err
		}
		if err := lockWrites(ctx, c.Tx, binding); err != nil {
			return err
		}
		var calendarID string
		err := c.Tx.QueryRow(ctx, `DELETE FROM cal_bindings WHERE id=$1 RETURNING calendar_id::text`, binding).Scan(&calendarID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE calendars SET default_for=NULL WHERE object_id=$1`, calendarID); err != nil {
			return err
		}
		return calendar.SetReadOnly(ctx, c, calendarID, false)
	})
}

// SyncNow is Sync asked for by the person whose connection it is.
func (s Service) SyncNow(ctx context.Context, id *domain.Identity, binding string) error {
	if err := s.member(ctx, id, "", func(c *ops.Call) error { return mineBound(ctx, c, binding) }); err != nil {
		return err
	}
	return s.Sync(ctx, binding)
}

// Status lists the accounts and chosen calendars of the caller; for the owner of
// the installation those of everybody.
func (s Service) Status(ctx context.Context, id *domain.Identity) (accounts []Account, bindings []Binding, err error) {
	err = s.member(ctx, id, "", func(c *ops.Call) error {
		me, all := c.ID.Principal.ID, c.ID.Principal.IsOwner
		rows, err := c.Tx.Query(ctx, `SELECT a.id::text, a.provider, a.name, a.allow_private, CASE WHEN a.owner_id=$1 THEN '' ELSE p.display_name END
			FROM cal_accounts a JOIN principals p ON p.id=a.owner_id WHERE a.owner_id=$1 OR $2 ORDER BY a.created_at, a.id`, me, all)
		if err != nil {
			return err
		}
		if accounts, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (a Account, err error) {
			return a, r.Scan(&a.ID, &a.Provider, &a.Name, &a.AllowPrivate, &a.Of)
		}); err != nil {
			return err
		}
		rows, err = c.Tx.Query(ctx, `SELECT b.id::text, b.account_id::text, b.calendar_id::text, o.title, a.provider, a.name, b.remote_name,
			b.remote_ref, b.may_write, b.past_days, b.future_days, (SELECT count(*) FROM cal_conflicts x WHERE x.binding_id=b.id),
			b.last_success, b.last_change, b.last_error
			FROM cal_bindings b JOIN cal_accounts a ON a.id=b.account_id JOIN objects o ON o.id=b.calendar_id
			WHERE a.owner_id=$1 OR $2 ORDER BY a.created_at, o.title, b.id`, me, all)
		if err != nil {
			return err
		}
		bindings, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (b Binding, err error) {
			return b, r.Scan(&b.ID, &b.AccountID, &b.CalendarID, &b.Calendar, &b.Provider, &b.Account, &b.RemoteName,
				&b.Ref, &b.Write, &b.PastDays, &b.FutureDays, &b.Conflicts, &b.LastSuccess, &b.LastChange, &b.LastError)
		})
		if err != nil {
			return err
		}
		// A calendar the caller cannot read stays listed, to be stopped or
		// disconnected, and tells nothing about itself.
		for i := range bindings {
			b := &bindings[i]
			cal, err := calendar.GetCalendar(ctx, c, b.CalendarID)
			b.Visibility, b.Person, b.Default = cal.Visibility, cal.Person, cal.Default
			if err != nil && domain.AsError(err).Code != domain.ErrNotFound.Code {
				return err
			}
			if err != nil {
				b.Calendar, b.RemoteName, b.Conflicts, b.LastChange = i18n.T("Kalendář bez přístupu"), i18n.T("název skrytý"), 0, ""
			}
		}
		return nil
	})
	return accounts, bindings, err
}

// --- synchronisation

type link struct {
	href, uid, object, etag, synced, raw, note string
}

type job struct {
	id, calendarID, ref, cursor string
	write                       bool
	past, future                int
	fullAt, emptySince          *time.Time
	lease                       string // of this claim alone
	account                     Account
	secret                      secret
	ownerID                     string
}

type counts struct{ in, out, removed, conflicts int }

func (n counts) String() string {
	return fmt.Sprintf(i18n.T("přijato %d, odesláno %d, odstraněno %d, sporných %d"), n.in, n.out, n.removed, n.conflicts)
}

// Loop synchronises what is due until the context ends.
func (s Service) Loop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "calendar sync", "code", domain.AsError(err).Code)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick runs every binding that is due.
func (s Service) Tick(ctx context.Context) error {
	var due []string
	if err := s.Runner.System(ctx, func(c *ops.Call) error {
		if !c.ModuleOn(ctx, domain.ModCalendar) {
			return nil
		}
		// A change made in the Hub does not wait for the next reading, only for
		// the end of the pause after a failure. Such ones go first.
		rows, err := c.Tx.Query(ctx, `SELECT id::text FROM (SELECT b.id, b.next_run, b.may_write AND NOT b.backing_off
				AND EXISTS(SELECT 1 FROM cal_changes x WHERE x.calendar_id=b.calendar_id) AS changed FROM cal_bindings b) d
			WHERE changed OR next_run IS NULL OR next_run<=$1 ORDER BY changed DESC, next_run NULLS FIRST, id`, c.Now)
		if err != nil {
			return err
		}
		due, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	}); err != nil {
		return err
	}
	for _, id := range due {
		if err := s.Sync(ctx, id); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "calendar sync failed", "binding", id, "code", domain.AsError(err).Code)
		}
	}
	return nil
}

// claim takes the lease of a binding; nil means somebody else has it.
func (s Service) claim(ctx context.Context, binding string) (*job, error) {
	var out *job
	err := s.Runner.System(ctx, func(c *ops.Call) error {
		var j job
		var account string
		// A write under way keeps its binding, however long its lease has been
		// over: what it confirms is stored before anybody reads the links.
		var free bool
		if err := c.Tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+writeKey+`)`, binding).Scan(&free); err != nil || !free {
			return err
		}
		err := c.Tx.QueryRow(ctx, `UPDATE cal_bindings SET lease=gen_random_uuid(), lease_until=$2 WHERE id=$1 AND (lease_until IS NULL OR lease_until<=$3)
			RETURNING id::text, lease::text, calendar_id::text, remote_ref, cursor, may_write, past_days, future_days, full_at, empty_since, account_id::text`,
			binding, c.Now.Add(leaseFor), c.Now).Scan(&j.id, &j.lease, &j.calendarID, &j.ref, &j.cursor, &j.write, &j.past, &j.future, &j.fullAt, &j.emptySince, &account)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &j
		// This run reads what they stand for; one that commits later stays.
		if _, err := c.Tx.Exec(ctx, `DELETE FROM cal_changes WHERE calendar_id=$1`, j.calendarID); err != nil {
			return err
		}
		j.account, j.secret, j.ownerID, err = s.open(ctx, c.Tx, account)
		return err
	})
	return out, err
}

// as runs fn in a transaction with the rights of the person who connected the
// account, after checking that they still may fill this calendar.
func (s Service) as(ctx context.Context, j *job, fn func(c *ops.Call) error) error {
	return s.Runner.System(ctx, func(c *ops.Call) error {
		return s.check(ctx, c, j, " FOR UPDATE", fn)
	})
}

// sending runs one request that changes something over there. The write lock and
// the sending lock are held until the answer is in and record has kept what it
// confirmed: a new sign-in or a withdrawal waits, so nothing can end the run in
// between. The permission is checked once the locks are ours, with every switch
// off and withdrawal confirmed by then; the rights lock is not kept for the time
// of the request.
func (s Service) sending(j *job, record func(c *ops.Call, w written) error) gate {
	return func(ctx context.Context, send sendFunc) error {
		// What was confirmed is kept even when the caller is leaving.
		keep := context.WithoutCancel(ctx)
		var failed error
		err := s.Runner.System(keep, func(c *ops.Call) error {
			if _, err := c.Tx.Exec(keep, `SELECT pg_advisory_xact_lock_shared(`+writeKey+`)`, j.id); err != nil {
				return err
			}
			if held, err := db.TryHoldSending(keep, c.Tx); err != nil || !held {
				return cmp.Or(err, errBusy)
			}
			if err := c.AtBoundary(keep, func(c *ops.Call) error {
				return s.check(keep, c, j, "", func(*ops.Call) error { return nil })
			}); err != nil {
				return err
			}
			limited, cancel := context.WithTimeout(ctx, writeTimeout)
			defer cancel()
			var w *written
			if w, failed = send(limited); failed != nil || w == nil {
				return failed
			}
			return record(c, *w)
		})
		return cmp.Or(failed, err)
	}
}

func (s Service) check(ctx context.Context, c *ops.Call, j *job, lock string, fn func(c *ops.Call) error) error {
	var mine bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cal_bindings WHERE id=$1 AND lease=$2 AND may_write=$3`+lock+`)`,
		j.id, j.lease, j.write).Scan(&mine); err != nil {
		return err
	}
	if !mine {
		return errStopped
	}
	if !c.ModuleOn(ctx, domain.ModCalendar) {
		return errOff
	}
	id, err := identity.Load(ctx, c.Tx, j.ownerID)
	if err != nil {
		return errRevoked
	}
	if !MayConnect(id) {
		return errRevoked
	}
	c = c.As(id)
	cal, err := calendar.GetCalendar(ctx, c, j.calendarID)
	if err != nil || !cal.Writable || !c.May(ctx, "event_list") {
		return errRevoked
	}
	return fn(c)
}

var (
	errRevoked = errors.New("calsync: the owner of the connection lost access")
	errStopped = errors.New("calsync: the binding changed meanwhile")
	errOff     = errors.New("calsync: the calendar module is off")
)

// Sync reads one binding and, where allowed, writes back.
func (s Service) Sync(ctx context.Context, binding string) error {
	j, err := s.claim(ctx, binding)
	if j == nil {
		return err
	}
	var n counts
	if err == nil {
		err = s.run(ctx, j, &n)
	}
	// The outcome is kept even when the caller is leaving.
	end := context.WithoutCancel(ctx)
	saveErr := s.Runner.System(end, func(c *ops.Call) error {
		message, wait := "", every(j.account.Provider)
		// One event that cannot be expressed there stops no other one, so the
		// next change does not wait for the pause either (backing_off).
		//
		// What somebody changed under the run is left to the next one, which
		// comes soon. It is said only when no run has succeeded for long.
		meanwhile := errors.Is(err, ErrPrecondition)
		switch {
		case errors.Is(err, errStopped):
			return nil
		case errors.Is(err, errBusy):
			// Put off: nothing is known of how the connection fares.
			_, e := c.Tx.Exec(end, `UPDATE cal_bindings SET lease=NULL, lease_until=NULL, next_run=$3 WHERE id=$1 AND lease=$2`,
				j.id, j.lease, c.Now.Add(time.Minute))
			return e
		case errors.Is(err, errOff):
			message = i18n.T("Modul kalendáře je vypnutý.")
		case errors.Is(err, errRevoked):
			message, wait = i18n.T("Vlastník připojení už do kalendáře nesmí zapisovat."), retry
		case meanwhile:
			message, wait = Message(err), time.Minute
		case err != nil:
			message, wait = Message(err), retry
		}
		_, e := c.Tx.Exec(end, `UPDATE cal_bindings SET lease=NULL, lease_until=NULL, next_run=$3, last_change=$5, backing_off=$10,
			last_error=CASE WHEN $8 AND coalesce(last_success, failing_since, $6)>$9 THEN '' ELSE $4 END,
			failing_since=CASE WHEN $4='' THEN NULL ELSE coalesce(failing_since, $6) END,
			last_success=CASE WHEN $4='' THEN $6 ELSE last_success END,
			empty_since=CASE WHEN $7 THEN coalesce(empty_since,$6) WHEN $4='' THEN NULL ELSE empty_since END WHERE id=$1 AND lease=$2`,
			j.id, j.lease, c.Now.Add(wait), message, n.String(), c.Now, errors.Is(err, ErrEmpty),
			meanwhile, c.Now.Add(-time.Hour), err != nil && !errors.Is(err, ErrUnsupported))
		return e
	})
	return errors.Join(err, saveErr)
}

func links(ctx context.Context, tx pgx.Tx, binding string) (map[string]link, error) {
	rows, err := tx.Query(ctx, `SELECT href, uid, coalesce(object_id::text,''), etag, synced_hash, raw, note FROM cal_links WHERE binding_id=$1`, binding)
	if err != nil {
		return nil, err
	}
	out := map[string]link{}
	var l link
	_, err = pgx.ForEachRow(rows, []any{&l.href, &l.uid, &l.object, &l.etag, &l.synced, &l.raw, &l.note}, func() error {
		out[l.href] = l
		return nil
	})
	return out, err
}

func saveLink(ctx context.Context, tx pgx.Tx, binding string, l link) error {
	_, err := tx.Exec(ctx, `INSERT INTO cal_links(binding_id,href,uid,object_id,etag,synced_hash,raw,note)
		VALUES($1,$2,$3,nullif($4,'')::uuid,$5,$6,$7,$8)
		ON CONFLICT (binding_id,href) DO UPDATE SET uid=excluded.uid, object_id=excluded.object_id, etag=excluded.etag,
			synced_hash=excluded.synced_hash, raw=excluded.raw, note=excluded.note`,
		binding, l.href, l.uid, l.object, l.etag, l.synced, l.raw, l.note)
	return err
}

const removedNote = "removed:"

// removedObject is the event a link remembers as removed by synchronisation.
func (l link) removedObject() string {
	id, _ := strings.CutPrefix(l.note, removedNote)
	if id == l.note {
		return ""
	}
	return id
}

// removed cancels an event that is gone over there and remembers which one it
// was: should it turn up at another address, it is the same event.
func removed(ctx context.Context, c *ops.Call, binding string, l link) error {
	if err := calendar.RemoveResource(ctx, c, l.object); err != nil {
		return err
	}
	if err := dropLink(ctx, c.Tx, binding, l.href); err != nil {
		return err
	}
	return saveLink(ctx, c.Tx, binding, link{href: aside(l.href, l.uid), uid: l.uid, note: removedNote + l.object})
}

// returned is the event of this identity that synchronisation removed, and
// forgets that it was; "" when there is none.
func returned(ctx context.Context, tx pgx.Tx, binding, uid string) (string, error) {
	if uid == "" {
		return "", nil
	}
	var note string
	err := tx.QueryRow(ctx, `DELETE FROM cal_links WHERE (binding_id,href)=(SELECT binding_id,href FROM cal_links
		WHERE binding_id=$1 AND uid=$2 AND object_id IS NULL AND starts_with(note,$3) ORDER BY href LIMIT 1) RETURNING note`,
		binding, uid, removedNote).Scan(&note)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return link{note: note}.removedObject(), err
}

// parkedNote marks the link of an event that another one pushed off its address
// while it had a change of the Hub's not sent yet: it waits for a decision.
const parkedNote = "parked"

// aside is where a link is kept that no longer has an address over there.
func aside(href, uid string) string { return href + "#gone:" + uid }

// absent says that the link stands for nothing over there, so nothing is asked
// about its address.
func (l link) absent() bool { return l.note == parkedNote || l.removedObject() != "" }

// otherIdentity says that the address of a link now holds another event.
func otherIdentity(href, uid string, items map[string]Item) bool {
	it, ok := items[href]
	return ok && !it.Bad && uid != "" && it.Res.UID != "" && it.Res.UID != uid
}

// relink puts the links where their events are now, before anything is taken
// over: an address says nothing about which event it is, the identity does. An
// event found at another address keeps its link, also in an exchange of
// addresses, and whether the other address comes in the same answer or came
// earlier as a second copy. An event whose address another identity took, and
// that is nowhere, is gone as if deleted. Returned are the deleted addresses
// that are left to handle.
func relink(ctx context.Context, c *ops.Call, j *job, known map[string]link, deleted []string, list []Item, n *counts) ([]string, error) {
	items := map[string]Item{}
	for _, it := range list {
		items[it.Href] = it
	}
	gone := map[string]bool{}
	for _, href := range deleted {
		gone[href] = true
	}
	// Links whose event is not at its address: deleted, replaced there, or
	// waiting without one.
	replaced, loose := map[string]bool{}, []string{}
	for href, l := range known {
		if l.object == "" || l.uid == "" {
			continue
		}
		replaced[href] = otherIdentity(href, l.uid, items)
		waiting := l.note == parkedNote
		if !waiting && !gone[href] && !replaced[href] {
			var err error
			if err = c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cal_conflicts WHERE binding_id=$1 AND href=$2 AND remote IS NULL)`,
				j.id, href).Scan(&waiting); err != nil {
				return nil, err
			}
		}
		if waiting || gone[href] || replaced[href] {
			loose = append(loose, href)
		}
	}
	slices.Sort(loose)
	order := slices.Sorted(maps.Keys(items))
	to, copies, taken := map[string]string{}, map[string]bool{}, map[string]bool{}
	for _, href := range loose {
		uid := known[href].uid
		for _, other := range order {
			it, l := items[other], known[other]
			free := l.object == "" || replaced[other]
			if other != href && free && !taken[other] && !gone[other] && !it.Bad && !it.Res.Master.Cancelled && it.Res.UID == uid {
				to[href] = other
				break
			}
		}
		if to[href] == "" {
			for _, other := range slices.Sorted(maps.Keys(known)) {
				l := known[other]
				if l.uid == uid && l.note == "duplicate" && !taken[other] && !gone[other] {
					to[href], copies[href] = other, true
					break
				}
			}
		}
		if to[href] != "" {
			taken[to[href]] = true
			continue
		}
		if !replaced[href] {
			continue
		}
		// Gone, and its address is another's now.
		l := known[href]
		local, err := calendar.LockResource(ctx, c, l.object)
		if err != nil {
			return nil, err
		}
		switch {
		case local.Gone:
			if err := dropLink(ctx, c.Tx, j.id, href); err != nil {
				return nil, err
			}
			delete(known, href)
		case j.write && local.Hash() != l.synced:
			to[href] = aside(href, uid)
			n.conflicts++
		default:
			n.removed++
			if err := removed(ctx, c, j.id, l); err != nil {
				return nil, err
			}
			delete(known, href)
		}
	}
	// All leave their addresses first: two may exchange them.
	move := func(from, at string) error {
		for _, table := range []string{`UPDATE cal_links SET href=$3 WHERE binding_id=$1 AND href=$2`,
			`UPDATE cal_conflicts SET href=$3 WHERE binding_id=$1 AND href=$2`} {
			if _, err := c.Tx.Exec(ctx, table, j.id, from, at); err != nil {
				return err
			}
		}
		return nil
	}
	moving := map[string]link{}
	for _, from := range loose {
		if to[from] == "" {
			continue
		}
		moving[from] = known[from]
		if err := move(from, "#moving:"+from); err != nil {
			return nil, err
		}
		delete(known, from)
	}
	for _, from := range loose {
		l, ok := moving[from]
		if !ok {
			continue
		}
		at := to[from]
		was := known[at]
		if err := dropLink(ctx, c.Tx, j.id, at); err != nil {
			return nil, err
		}
		if err := move("#moving:"+from, at); err != nil {
			return nil, err
		}
		l.href, l.note = at, ""
		switch {
		case copies[from]:
			// What is there now was not kept: everything is read again.
			l.etag, l.raw = "", was.raw
			if _, err := c.Tx.Exec(ctx, `UPDATE cal_bindings SET full_at=NULL, next_run=NULL WHERE id=$1`, j.id); err != nil {
				return nil, err
			}
		case at == aside(from, l.uid):
			l.note = parkedNote
		}
		if err := saveLink(ctx, c.Tx, j.id, l); err != nil {
			return nil, err
		}
		if l.note == parkedNote {
			if err := keep(ctx, c, j.id, l.object, Item{Href: at}, true); err != nil {
				return nil, err
			}
		}
		known[at] = l
	}
	var left []string
	for _, href := range deleted {
		if _, ok := to[href]; !ok {
			left = append(left, href)
		}
	}
	return left, nil
}

// dropLink forgets an event that is gone on both sides, with its conflict.
func dropLink(ctx context.Context, tx pgx.Tx, binding, href string) error {
	if err := settled(ctx, tx, binding, href); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM cal_links WHERE binding_id=$1 AND href=$2`, binding, href)
	return err
}

// settled closes the conflict of an event: there is nothing left to decide.
func settled(ctx context.Context, tx pgx.Tx, binding, href string) error {
	_, err := tx.Exec(ctx, `DELETE FROM cal_conflicts WHERE binding_id=$1 AND href=$2`, binding, href)
	return err
}

// agreed closes a conflict when the Hub has come to say what the other side
// said; the link then holds that version. false: it stays open.
func agreed(ctx context.Context, c *ops.Call, binding string, l link) (bool, error) {
	var remote *calendar.Resource
	err := c.Tx.QueryRow(ctx, `SELECT remote, remote_etag, remote_raw FROM cal_conflicts WHERE binding_id=$1 AND href=$2`,
		binding, l.href).Scan(&remote, &l.etag, &l.raw)
	if err != nil {
		return false, err
	}
	local, err := calendar.ReadResource(ctx, c, l.object)
	if err != nil {
		return false, err
	}
	switch {
	case remote == nil && local.Gone:
		return true, dropLink(ctx, c.Tx, binding, l.href)
	case remote == nil || local.Gone || local.Hash() != remote.Hash():
		return false, nil
	}
	l.synced = local.Hash()
	if err := settled(ctx, c.Tx, binding, l.href); err != nil {
		return false, err
	}
	return true, saveLink(ctx, c.Tx, binding, l)
}

func conflicted(ctx context.Context, tx pgx.Tx, binding, href string) (bool, error) {
	var found bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cal_conflicts WHERE binding_id=$1 AND href=$2)`, binding, href).Scan(&found)
	return found, err
}

// keep stores the other side's version for a person to decide.
func keep(ctx context.Context, c *ops.Call, binding, object string, it Item, deleted bool) error {
	var remote []byte
	if !deleted {
		var err error
		if remote, err = json.Marshal(it.Res); err != nil {
			return err
		}
	}
	_, err := c.Tx.Exec(ctx, `INSERT INTO cal_conflicts(id,binding_id,href,object_id,remote,remote_etag,remote_raw,created_at)
		VALUES(gen_random_uuid(),$1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (binding_id,href) DO UPDATE SET remote=excluded.remote, remote_etag=excluded.remote_etag, remote_raw=excluded.remote_raw`,
		binding, it.Href, object, remote, it.ETag, it.Raw, c.Now)
	return err
}

// within tells whether the event touches the chosen range.
func within(r calendar.Resource, from, to recur.Date, loc *time.Location) bool {
	specs := []calendar.Spec{r.Master}
	for _, o := range r.Overrides {
		specs = append(specs, o)
	}
	for _, s := range specs {
		list, err := s.Occurrences(calendar.Window{From: from, To: to, Loc: loc}, nil)
		if err != nil || len(list) > 0 {
			return true
		}
	}
	return false
}

func (s Service) run(ctx context.Context, j *job, n *counts) error {
	p, err := s.provider(j.account, j.secret)
	if err != nil {
		return err
	}
	loc := s.Runner.Env.Location
	now := s.Runner.Env.Now()
	today := recur.DateOf(now, loc)
	from, to := today.AddDays(-j.past), today.AddDays(j.future)
	q, err := s.request(ctx, j, from, to, j.cursor == "" || j.fullAt == nil || now.Sub(*j.fullAt) >= fullAge)
	if err != nil {
		return err
	}
	d, err := p.Changes(ctx, q)
	if errors.Is(err, ErrCursorExpired) {
		// Everything is listed now, with the same care as when that is planned.
		if q, err = s.request(ctx, j, from, to, true); err != nil {
			return err
		}
		d, err = p.Changes(ctx, q)
	}
	if err != nil {
		return err
	}
	if err := s.apply(ctx, j, d, from, to, n); err != nil {
		return err
	}
	if !j.write {
		return nil
	}
	return s.push(ctx, j, p, from, n)
}

// request says what a reading asks for. A full one lists what there is, so it
// also names what the Hub has in the range.
func (s Service) request(ctx context.Context, j *job, from, to recur.Date, full bool) (Request, error) {
	var known map[string]link
	var inRange []string
	if err := s.as(ctx, j, func(c *ops.Call) (err error) {
		if known, err = links(ctx, c.Tx, j.id); err != nil || !full {
			return err
		}
		for href, l := range known {
			if l.object == "" || l.absent() {
				continue
			}
			local, err := calendar.ReadResource(ctx, c, l.object)
			if err != nil {
				return err
			}
			if !local.Gone && within(local.Resource, from, to, c.Location) {
				inRange = append(inRange, href)
			}
		}
		slices.Sort(inRange)
		return nil
	}); err != nil {
		return Request{}, err
	}
	loc := s.Runner.Env.Location
	q := Request{Ref: j.ref, Cursor: j.cursor, Known: map[string]string{}, From: from.In(loc), To: to.In(loc), InRange: inRange}
	if full {
		q.Cursor = ""
	}
	for href, l := range known {
		// What was left out is looked at again when everything is listed.
		if !l.absent() && (!full || l.note == "") {
			q.Known[href] = l.etag
		}
	}
	return q, nil
}

func (s Service) apply(ctx context.Context, j *job, d Delta, from, to recur.Date, n *counts) error {
	return s.as(ctx, j, func(c *ops.Call) error {
		known, err := links(ctx, c.Tx, j.id)
		if err != nil {
			return err
		}
		deleted := d.Deleted
		if d.Full {
			present := map[string]bool{}
			for _, h := range d.Present {
				present[h] = true
			}
			gone := map[string]bool{}
			for _, h := range d.Deleted {
				gone[h] = true
			}
			missing := 0
			for href, l := range known {
				if present[href] || l.absent() {
					continue
				}
				if l.object != "" {
					local, err := calendar.ReadResource(ctx, c, l.object)
					if err != nil {
						return err
					}
					// Events outside the range are not listed; that is no deletion.
					if !local.Gone && !within(local.Resource, from, to, c.Location) {
						continue
					}
					if !local.Gone && !gone[href] {
						missing++
					}
				}
				deleted = append(deleted, href)
			}
			// An empty answer where there were events is taken for a fault, not
			// for a wipe. A subscription can really lose its last event: it is
			// believed when it stays empty for a day.
			if len(d.Present) == 0 && missing > 0 &&
				(j.account.Provider != ICS || j.emptySince == nil || c.Now.Sub(*j.emptySince) < fullAge) {
				return ErrEmpty
			}
		}
		deleted, err = relink(ctx, c, j, known, deleted, d.Items, n)
		if err != nil {
			return err
		}
		// What changes or removes an event here may delete or cancel: it is put off
		// while a message is on its way. New events take nothing from anybody.
		there := func(href string) bool { return known[href].object != "" }
		if slices.ContainsFunc(deleted, there) || slices.ContainsFunc(d.Items, func(it Item) bool { return there(it.Href) }) {
			if held, err := ops.TryHoldSends(ctx, c.Tx); err != nil || !held {
				return cmp.Or(err, errBusy)
			}
		}
		if err := lockIdentities(ctx, c, j.calendarID, known, d.Items); err != nil {
			return err
		}
		for _, it := range d.Items {
			// One broken event does not stop the others.
			err := c.Nested(ctx, func(c *ops.Call) error { return s.take(ctx, c, j, known[it.Href], it, from, to, n) })
			if err != nil {
				if domain.AsError(err).Status >= 500 {
					return err
				}
				slog.WarnContext(ctx, "calendar event left out", "binding", j.id, "code", domain.AsError(err).Code)
			}
		}
		for _, href := range deleted {
			l, ok := known[href]
			if !ok || l.absent() {
				continue
			}
			if l.object != "" {
				local, err := calendar.LockResource(ctx, c, l.object)
				if err != nil {
					return err
				}
				if !local.Gone && j.write && local.Hash() != l.synced {
					n.conflicts++
					if err := keep(ctx, c, j.id, l.object, Item{Href: href}, true); err != nil {
						return err
					}
					continue
				}
				if !local.Gone {
					n.removed++
					if err := removed(ctx, c, j.id, l); err != nil {
						return err
					}
					continue
				}
			}
			if err := dropLink(ctx, c.Tx, j.id, href); err != nil {
				return err
			}
		}
		full := j.fullAt
		if d.Full {
			full = &c.Now
		}
		if slices.ContainsFunc(slices.Collect(maps.Values(known)), func(l link) bool { return l.etag == "" && l.object != "" }) {
			full = nil // a moved event still has to be read
		}
		_, err = c.Tx.Exec(ctx, `UPDATE cal_bindings SET cursor=$2, full_at=$3 WHERE id=$1`, j.id, d.Cursor, full)
		return err
	})
}

// lockIdentities lets only one connection at a time look for and insert an
// identity within a space. All of a run are taken at once and in one order, so
// that two runs cannot wait for each other.
func lockIdentities(ctx context.Context, c *ops.Call, calendarID string, known map[string]link, items []Item) error {
	var uids []string
	for _, it := range items {
		if !it.Bad && it.Res.UID != "" && known[it.Href].object == "" {
			uids = append(uids, it.Res.UID)
		}
	}
	slices.Sort(uids)
	for _, uid := range slices.Compact(uids) {
		if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('calendar.uid.'||o.space_id::text||' '||$2::text,0))
			FROM objects o WHERE o.id=$1`, calendarID, uid); err != nil {
			return err
		}
	}
	return nil
}

// seriesAt is the occurrence at key as the series has it, on its own.
func seriesAt(s calendar.Spec, key string) (calendar.Spec, bool) {
	day, clock, _ := strings.Cut(key, "T")
	date, err := recur.ParseDate(day)
	s.Date, s.Time, s.Later, s.Rule, s.ExDates, s.RDates = date, clock, false, nil, nil, nil
	return s, err == nil
}

// plain drops the changed occurrences that change nothing, where the Hub keeps
// none of its own. Google leaves such a one behind when a change is taken back;
// taken over, it would not follow the series any more.
func plain(res, here calendar.Resource) calendar.Resource {
	res.Overrides = maps.Clone(res.Overrides)
	maps.DeleteFunc(res.Overrides, func(key string, o calendar.Spec) bool {
		if _, kept := here.Overrides[key]; kept {
			return false
		}
		series, ok := seriesAt(res.Master, key)
		return ok && same(o, series)
	})
	return res
}

// agrees tells whether what was read back says what was written. Left out of
// the comparison is what no reader would see: a changed occurrence that changes
// nothing, and notes about what is not an occurrence of the series.
func agrees(written, got calendar.Resource, household *time.Location) bool {
	seen := func(r calendar.Resource) string {
		r.Master.ExDates = slices.DeleteFunc(slices.Clone(r.Master.ExDates), func(key string) bool {
			day, _, _ := strings.Cut(key, "T")
			date, err := recur.ParseDate(day)
			return err != nil || !occurs(r.Master, date, key, household)
		})
		slices.Sort(r.Master.ExDates)
		r.Master.ExDates = slices.Compact(r.Master.ExDates)
		return r.Hash()
	}
	written = plain(written, calendar.Resource{})
	return seen(written) == seen(plain(got, written))
}

// datable: around the year 1 a day before does not exist for the database.
// Birthdays of an unknown year come as 1604.
func datable(r calendar.Resource) bool {
	const first = 1000
	for _, s := range r.Overrides {
		if s.Date.Year < first {
			return false
		}
	}
	return r.Master.Date.Year >= first
}

// take brings one remote event in.
func (s Service) take(ctx context.Context, c *ops.Call, j *job, l link, it Item, from, to recur.Date, n *counts) error {
	if it.Bad || !datable(it.Res) {
		return nil
	}
	var here calendar.Resource
	if l.object != "" {
		local, err := calendar.ReadResource(ctx, c, l.object)
		if err != nil {
			return err
		}
		here = local.Resource
	}
	it.Res = plain(it.Res, here)
	uid := it.Res.UID
	l.href, l.uid, l.etag, l.raw = it.Href, uid, it.ETag, it.Raw
	// Taking a version over leaves nothing to decide.
	store := func(id string) error {
		if err := settled(ctx, c.Tx, j.id, it.Href); err != nil {
			return err
		}
		id, err := calendar.StoreResource(ctx, c, j.calendarID, id, it.Res)
		if err != nil {
			return err
		}
		local, err := calendar.ReadResource(ctx, c, id)
		if err != nil {
			return err
		}
		l.object, l.synced, l.note = id, local.Hash(), ""
		n.in++
		return saveLink(ctx, c.Tx, j.id, l)
	}
	if l.object == "" {
		if it.Res.Master.Cancelled {
			return nil
		}
		// The same identity twice is one event: ours waiting to be written, or
		// one that reached us another way.
		other, inCalendar, err := calendar.ByUID(ctx, c, j.calendarID, uid)
		if err != nil {
			return err
		}
		if other != "" && uid != "" {
			var linked bool
			if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cal_links WHERE binding_id=$1 AND object_id=$2)`, j.id, other).Scan(&linked); err != nil {
				return err
			}
			if inCalendar == j.calendarID && !linked {
				local, err := calendar.ReadResource(ctx, c, other)
				if err != nil {
					return err
				}
				l.object, l.synced = other, local.Hash()
				if l.synced != it.Res.Hash() {
					n.conflicts++
					if err := keep(ctx, c, j.id, other, it, false); err != nil {
						return err
					}
				}
				return saveLink(ctx, c.Tx, j.id, l)
			}
			l.note = "duplicate"
			return saveLink(ctx, c.Tx, j.id, l)
		}
		// It was removed here because it had left its old address: it is the same
		// event, with all the Hub keeps for it.
		back, err := returned(ctx, c.Tx, j.id, uid)
		if err != nil {
			return err
		}
		if back != "" {
			return store(back)
		}
		if !within(it.Res, from, to, c.Location) {
			l.note = "outside"
			return saveLink(ctx, c.Tx, j.id, l)
		}
		return store("")
	}
	local, err := calendar.LockResource(ctx, c, l.object)
	if err != nil {
		return err
	}
	// Time blocked for a task does not start repeating by itself: a person says.
	series := false
	if j.write && !local.Gone && it.Res.Repeats() && it.Res.Hash() != l.synced {
		if series, err = calendar.Blocks(ctx, c, l.object); err != nil {
			return err
		}
	}
	switch {
	case it.Res.Master.Cancelled:
		if !local.Gone && j.write && local.Hash() != l.synced {
			n.conflicts++
			return keep(ctx, c, j.id, l.object, it, true)
		}
		n.removed++
		return removed(ctx, c, j.id, l)
	case !local.Gone && local.Hash() == it.Res.Hash():
		l.synced = local.Hash() // both sides already say the same
		if err := settled(ctx, c.Tx, j.id, it.Href); err != nil {
			return err
		}
		return saveLink(ctx, c.Tx, j.id, l)
	case j.write && it.Res.Hash() == l.synced:
		// Over there it says what was last agreed on: only the Hub differs, and
		// that is written by the sending part.
		if err := settled(ctx, c.Tx, j.id, it.Href); err != nil {
			return err
		}
		return saveLink(ctx, c.Tx, j.id, l)
	case j.write && (series || local.Gone || local.Hash() != l.synced):
		n.conflicts++
		old := l
		if err := keep(ctx, c, j.id, l.object, it, false); err != nil {
			return err
		}
		// The link keeps what was last agreed on.
		old.etag = it.ETag
		return saveLink(ctx, c.Tx, j.id, old)
	case local.Gone && local.CalendarID == "":
		return store("") // deleted here altogether: nothing to come back to
	}
	// A cancelled event comes back as itself, with all the Hub keeps for it.
	return store(l.object)
}

// push writes local changes back. Each network call is outside a transaction
// and its result is saved at once.
func (s Service) push(ctx context.Context, j *job, p Provider, from recur.Date, n *counts) error {
	type change struct {
		l      link
		res    calendar.Resource
		remove bool
	}
	var list []change
	if err := s.as(ctx, j, func(c *ops.Call) error {
		known, err := links(ctx, c.Tx, j.id)
		if err != nil {
			return err
		}
		linked := map[string]bool{}
		for href, l := range known {
			if l.object == "" {
				continue
			}
			linked[l.object] = true
			open, err := conflicted(ctx, c.Tx, j.id, href)
			if err != nil {
				return err
			}
			if open {
				if _, err := agreed(ctx, c, j.id, l); err != nil {
					return err
				}
				continue // a change after the agreement goes with the next run
			}
			local, err := calendar.ReadResource(ctx, c, l.object)
			if err != nil {
				return err
			}
			switch {
			case local.Gone:
				list = append(list, change{l: l, remove: true})
			case !local.Locked && local.Hash() != l.synced:
				res := local.Resource
				res.UID = l.uid
				list = append(list, change{l: l, res: res})
			}
		}
		fresh, err := calendar.Candidates(ctx, c, j.calendarID, from.String(), slices.Collect(maps.Keys(linked)))
		if err != nil {
			return err
		}
		for _, x := range fresh {
			local, err := calendar.ReadResource(ctx, c, x.ID)
			if err != nil {
				return err
			}
			list = append(list, change{l: link{object: x.ID, uid: x.UID}, res: local.Resource})
		}
		return nil
	}); err != nil {
		return err
	}
	var failed error
	for _, ch := range list {
		// Writing may have been taken back in the meantime.
		if err := s.as(ctx, j, func(*ops.Call) error { return nil }); err != nil {
			return err
		}
		it := Item{Href: ch.l.href, ETag: ch.l.etag, Raw: ch.l.raw, Res: ch.res}
		// Each confirmed request is remembered at once, before anything else can
		// end the run.
		gated := context.WithValue(ctx, gateKey{}, s.sending(j, func(c *ops.Call, w written) error {
			l := ch.l
			l.href, l.etag, l.raw, l.uid = w.item.Href, w.item.ETag, w.item.Raw, w.item.Res.UID
			if w.whole {
				l.synced = ch.res.Hash()
			}
			return saveLink(context.WithoutCancel(ctx), c.Tx, j.id, l)
		}))
		var err error
		if ch.remove {
			err = p.Delete(gated, j.ref, it)
		} else {
			it, err = p.Put(gated, j.ref, it)
		}
		var half *partial
		if errors.As(err, &half) {
			// Part of it is there: remember it, so that the next run finishes
			// the rest instead of finding a change on both sides.
			l := ch.l
			l.href, l.etag, l.raw, l.uid = it.Href, it.ETag, it.Raw, it.Res.UID
			if saveErr := s.as(ctx, j, func(c *ops.Call) error { return saveLink(ctx, c.Tx, j.id, l) }); saveErr != nil {
				return saveErr
			}
		}
		if errors.Is(err, ErrPrecondition) {
			// Changed over there: the next reading finds both versions.
			failed = cmp.Or(failed, err)
			continue
		}
		if errors.Is(err, ErrUnsupported) {
			failed = err
			continue
		}
		if err != nil {
			return err
		}
		if !ch.remove && !agrees(ch.res, it.Res, s.Runner.Env.Location) {
			// Written, and yet something else is there. It is not agreed on, and
			// writing it over and over would not help: a person decides.
			if err := s.as(ctx, j, func(c *ops.Call) error {
				l := ch.l
				l.href, l.etag, l.raw, l.uid = it.Href, it.ETag, it.Raw, it.Res.UID
				if err := saveLink(ctx, c.Tx, j.id, l); err != nil {
					return err
				}
				return keep(ctx, c, j.id, l.object, it, false)
			}); err != nil {
				return err
			}
			n.conflicts++
			continue
		}
		if err := s.as(ctx, j, func(c *ops.Call) error {
			if ch.remove {
				return dropLink(ctx, c.Tx, j.id, ch.l.href)
			}
			l := ch.l
			l.href, l.etag, l.raw, l.synced, l.uid = it.Href, it.ETag, it.Raw, ch.res.Hash(), it.Res.UID
			return saveLink(ctx, c.Tx, j.id, l)
		}); err != nil {
			return err
		}
		n.out++
	}
	return failed
}

// --- conflicts

// Version is one side of a conflict, for a person to compare.
type Version struct {
	Title, When, Place, Note string
	Changes                  []string // occurrences in which the two sides differ
	Deleted                  bool
}

// Conflict is an event changed on both sides. Seen stands for the two versions
// shown; a decision applies to them only.
type Conflict struct {
	ID, EventID, Calendar, Seen string
	Hub, Remote                 Version
}

func when(s calendar.Spec) string {
	out := s.Date.String()
	if s.AllDay && s.Days > 1 {
		out += i18n.T(" až ") + s.Date.AddDays(s.Days-1).String()
	}
	if !s.AllDay {
		out += fmt.Sprintf(" %s (%s), %d min", s.Time, s.TZ, s.Minutes)
		if s.Later {
			out += i18n.T(", podruhé po posunu hodin")
		}
	}
	return out
}

func version(s calendar.Spec) Version {
	v := Version{Title: s.Title, When: when(s), Place: s.Place, Note: s.Note}
	if s.Rule != nil {
		v.When += ", " + s.Rule.Describe()
	}
	return v
}

// occurrence says what one side does with an occurrence of the series.
func occurrence(r calendar.Resource, key string) string {
	if o, ok := r.Overrides[key]; ok {
		out := when(o) + " " + o.Title
		for _, x := range []string{o.Place, o.Note} {
			if x != "" {
				out += ", " + x
			}
		}
		return out
	}
	if slices.Contains(r.Master.ExDates, key) {
		return i18n.T("zrušen")
	}
	if slices.Contains(r.Master.RDates, key) {
		return i18n.T("přidaný termín")
	}
	return i18n.T("podle série")
}

// differences are the occurrences each side has its own way.
func differences(a, b calendar.Resource) (ofA, ofB []string) {
	var keys []string
	for _, r := range []calendar.Resource{a, b} {
		keys = append(keys, slices.Collect(maps.Keys(r.Overrides))...)
		keys = append(append(keys, r.Master.ExDates...), r.Master.RDates...)
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		x, y := occurrence(a, key), occurrence(b, key)
		if x != y {
			label := i18n.T("Výskyt ") + strings.Replace(key, "T", " ", 1) + ": "
			ofA, ofB = append(ofA, label+x), append(ofB, label+y)
		}
	}
	return ofA, ofB
}

func seen(local calendar.Local, remote *calendar.Resource) string {
	side := func(r *calendar.Resource, gone bool) string {
		if gone || r == nil {
			return "-"
		}
		return r.Hash()
	}
	return side(&local.Resource, local.Gone) + "." + side(remote, false)
}

// Conflicts lists what waits for a decision in the caller's connections (those of
// everybody for the owner of the installation), of calendars they can read.
func (s Service) Conflicts(ctx context.Context, id *domain.Identity) (out []Conflict, err error) {
	err = s.member(ctx, id, "", func(c *ops.Call) error {
		rows, err := c.Tx.Query(ctx, `SELECT x.id::text, x.object_id::text, b.calendar_id::text, x.remote FROM cal_conflicts x
			JOIN cal_bindings b ON b.id=x.binding_id JOIN cal_accounts a ON a.id=b.account_id
			WHERE a.owner_id=$1 OR $2 ORDER BY x.created_at, x.id`, c.ID.Principal.ID, c.ID.Principal.IsOwner)
		if err != nil {
			return err
		}
		type stored struct {
			id, event, calendar string
			remote              *calendar.Resource
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x stored, err error) {
			return x, r.Scan(&x.id, &x.event, &x.calendar, &x.remote)
		})
		if err != nil {
			return err
		}
		for _, x := range list {
			cal, err := calendar.GetCalendar(ctx, c, x.calendar)
			if err != nil && domain.AsError(err).Code == domain.ErrNotFound.Code {
				continue
			}
			if err != nil {
				return err
			}
			local, err := calendar.ReadResource(ctx, c, x.event)
			if err != nil {
				return err
			}
			v := Conflict{ID: x.id, EventID: x.event, Calendar: cal.Title, Seen: seen(local, x.remote),
				Hub: version(local.Master), Remote: Version{Deleted: true}}
			v.Hub.Deleted = local.Gone
			if x.remote != nil {
				v.Remote = version(x.remote.Master)
				if !local.Gone {
					v.Hub.Changes, v.Remote.Changes = differences(local.Resource, *x.remote)
					blocked, err := calendar.Blocks(ctx, c, x.event)
					if err != nil {
						return err
					}
					if blocked && x.remote.Repeats() {
						v.Remote.Changes = append(v.Remote.Changes, i18n.T("Z události se stane řada, která nemůže blokovat čas na úkol: přijetím se vazba na úkol zruší."))
					}
				}
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

var errMoved = domain.ErrStateConflict.WithMessage(i18n.T("Jedna z verzí se mezitím změnila. Zkontrolujte obě znovu a rozhodněte."))

// Resolve decides a conflict: keepHub writes the Hub's version over the other,
// otherwise the other one replaces the Hub's. shown is Conflict.Seen.
func (s Service) Resolve(ctx context.Context, id *domain.Identity, conflict string, keepHub bool, shown string) error {
	solved := domain.ErrNotFound.WithMessage(i18n.T("Tento spor už je vyřešený."))
	if !core.ValidID(conflict) {
		return solved
	}
	change := s.member
	if !keepHub {
		change = s.removing // the version from over there may cancel or delete
	}
	return change(ctx, id, "calendar.conflict.resolve", func(c *ops.Call) error {
		var binding, href, object, etag, raw, calendarID string
		var remote *calendar.Resource
		// The binding first, as synchronisation does.
		err := c.Tx.QueryRow(ctx, `SELECT b.id::text, b.calendar_id::text FROM cal_bindings b
			WHERE b.id=(SELECT binding_id FROM cal_conflicts WHERE id=$1) FOR UPDATE`, conflict).Scan(&binding, &calendarID)
		if errors.Is(err, pgx.ErrNoRows) {
			return solved
		}
		if err != nil {
			return err
		}
		if err := mineBound(ctx, c, binding); err != nil {
			if domain.AsError(err).Code == domain.ErrNotFound.Code {
				return solved // somebody else's is as good as none
			}
			return err
		}
		err = c.Tx.QueryRow(ctx, `DELETE FROM cal_conflicts WHERE id=$1
			RETURNING href, object_id::text, remote_etag, remote_raw, remote`, conflict).Scan(&href, &object, &etag, &raw, &remote)
		if errors.Is(err, pgx.ErrNoRows) {
			return solved
		}
		if err != nil {
			return err
		}
		cal, err := calendar.GetCalendar(ctx, c, calendarID)
		if err != nil {
			return err
		}
		if !cal.Writable {
			return domain.ErrForbidden
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE cal_bindings SET next_run=NULL WHERE id=$1`, binding); err != nil {
			return err
		}
		local, err := calendar.LockResource(ctx, c, object)
		if err != nil {
			return err
		}
		if seen(local, remote) != shown {
			return errMoved
		}
		known, err := links(ctx, c.Tx, binding)
		if err != nil {
			return err
		}
		l := known[href]
		l.href, l.object, l.etag, l.raw = href, object, etag, raw
		switch {
		case keepHub && remote == nil:
			// Deleted over there: write it anew.
			return dropLink(ctx, c.Tx, binding, href)
		case keepHub:
			l.synced = remote.Hash() // the Hub's version now differs and is sent
			return saveLink(ctx, c.Tx, binding, l)
		case remote == nil || remote.Master.Cancelled:
			return removed(ctx, c, binding, l)
		}
		// A cancelled event comes back as itself.
		target := object
		if local.CalendarID == "" {
			target = ""
		}
		if l.object, err = calendar.StoreResource(ctx, c, calendarID, target, *remote); err != nil {
			return err
		}
		stored, err := calendar.ReadResource(ctx, c, l.object)
		if err != nil {
			return err
		}
		l.uid, l.synced = remote.UID, stored.Hash()
		return saveLink(ctx, c.Tx, binding, l)
	})
}
