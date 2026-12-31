package notify

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"familyhub/internal/connect"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// InboxItem is a reminder as its recipient sees it in the Hub.
type InboxItem struct {
	ID       string            `json:"id"`
	State    string            `json:"state"` // sent, missed, failed, confirmed
	At       time.Time         `json:"at"`
	When     string            `json:"when"`
	Title    string            `json:"title"`
	Body     string            `json:"body,omitempty"`
	RecordID string            `json:"record_id"`
	Actions  []string          `json:"actions,omitempty"`
	Channels map[string]string `json:"channels"` // hub or the name of a phone -> state
	URL      string            `json:"-"`
	Offered  []Action          `json:"-"`
}

type Inbox struct {
	Items []InboxItem `json:"items"`
}

func (i Inbox) Text() string {
	if len(i.Items) == 0 {
		return i18n.T("Žádná upozornění.")
	}
	var b strings.Builder
	for _, n := range i.Items {
		b.WriteString(n.When + " " + n.Title)
		if n.State == "missed" {
			b.WriteString(i18n.T(" (zmeškané)"))
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

type listIn struct {
	All bool `json:"all,omitempty" desc:"I potvrzená za posledních 30 dní."`
}

// inboxSize is how many reminders the inbox shows at once.
const inboxSize = 100

// list reads on until the inbox is full: what is done meanwhile takes no place.
func list(ctx context.Context, c *ops.Call, in listIn) (Inbox, error) {
	out := Inbox{Items: []InboxItem{}}
	kinds := core.Readable(ctx, c)
	var last *Notice
	for {
		found, err := inboxPage(ctx, c, in.All, kinds, last)
		if err != nil {
			return Inbox{}, err
		}
		for _, x := range found {
			at := x.n.At.UTC()
			x.item.ID, x.item.RecordID, x.item.At, x.item.When = x.n.ID, x.n.ObjectID, at, c.When(recur.Date{}, &at)
			m, ok, err := text(ctx, c, x.n)
			if err != nil {
				return Inbox{}, err
			}
			if ok {
				x.item.Title, x.item.Body, x.item.URL, x.item.Offered = m.Title, m.Body, m.URL, m.Actions
				for _, a := range m.Actions {
					x.item.Actions = append(x.item.Actions, a.Name)
				}
			} else if !in.All {
				continue // done meanwhile, nothing waits here
			}
			if out.Items = append(out.Items, x.item); len(out.Items) == inboxSize {
				return out, nil
			}
		}
		if len(found) < inboxSize {
			return out, nil
		}
		last = &found[len(found)-1].n
	}
}

type inboxRow struct {
	n    Notice
	item InboxItem // state, channels and the title of the record
}

func inboxPage(ctx context.Context, c *ops.Call, all bool, kinds []string, after *Notice) ([]inboxRow, error) {
	args := pgx.NamedArgs{"scope_me": c.ID.Principal.ID, "all": all, "since": c.Now.AddDate(0, 0, -30), "kinds": kinds, "size": inboxSize, "at": nil, "id": nil}
	if after != nil {
		args["at"], args["id"] = after.At, after.ID
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+noticeColumns+`, n.state, o.title,
		coalesce((SELECT jsonb_object_agg(coalesce(v.name,d.channel), d.state) FROM deliveries d LEFT JOIN notify_devices v ON v.id::text=d.channel
			WHERE d.notice_id=n.id AND d.at=n.at),'{}')
		FROM notices n JOIN objects o ON o.id=n.object_id
		WHERE n.principal_id=@scope_me AND `+core.Visible("o")+` AND o.kind=ANY(@kinds) AND n.at > @since
		AND (@at::timestamptz IS NULL OR (n.at, n.id) < (@at::timestamptz, @id::uuid))
		AND (n.state IN ('sent','missed','failed') OR (@all AND n.state='confirmed')) ORDER BY n.at DESC, n.id DESC LIMIT @size`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (x inboxRow, err error) {
		n := &x.n
		err = r.Scan(&n.ID, &n.ObjectID, &n.Recipient, &n.Kind, &n.Occurrence, &n.Key, &n.At, &n.Exact, &n.Latest, &n.ObjectKind, &x.item.State, &x.item.Title, &x.item.Channels)
		return x, err
	})
}

type confirmIn struct {
	ID     string `json:"id,omitempty" desc:"ID upozornění; bez něj všechna doručená."`
	Action string `json:"action,omitempty" desc:"Akce z nabídky upozornění: done = hotovo, snooze15 = odložit o 15 minut. Bez ní jen označí za přečtené." max:"30"`
}

type confirmed struct {
	Confirmed int `json:"confirmed"`
}

func confirm(ctx context.Context, c *ops.Call, in confirmIn) (confirmed, error) {
	if in.ID == "" {
		if in.Action != "" {
			return confirmed{}, domain.ErrInvalid.WithMessage(i18n.T("Akce patří k jednomu upozornění, uveďte id."))
		}
		return confirmAll(ctx, c)
	}
	if !core.ValidID(in.ID) {
		return confirmed{}, domain.ErrNotFound
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+noticeColumns+` FROM notices n JOIN objects o ON o.id=n.object_id
		WHERE n.id=@id AND n.principal_id=@me AND `+core.Visible("o"), core.Args(c, pgx.NamedArgs{"id": in.ID, "me": c.ID.Principal.ID}))
	if err != nil {
		return confirmed{}, err
	}
	n, err := pgx.CollectExactlyOneRow(rows, scanNotice)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.May(ctx, core.KindOf(n.ObjectKind).Tool)) {
		return confirmed{}, domain.ErrNotFound
	}
	if err != nil {
		return confirmed{}, err
	}
	return confirmed{1}, act(ctx, c, n, in.Action)
}

// confirmAll marks just what the inbox shows.
func confirmAll(ctx context.Context, c *ops.Call) (confirmed, error) {
	inbox, err := list(ctx, c, listIn{})
	if err != nil {
		return confirmed{}, err
	}
	ids := make([]string, len(inbox.Items))
	for i, n := range inbox.Items {
		ids[i] = n.ID
	}
	n, err := seen(ctx, c, ids...)
	return confirmed{n}, err
}

// act runs as the recipient and marks the notice as seen by a person. The module
// locks its record first; notices and deliveries follow, everywhere in this order.
func act(ctx context.Context, c *ops.Call, n Notice, action string) error {
	if action != "" {
		src := sources[n.Kind]
		if src.Act == nil {
			return domain.ErrInvalid.WithMessage(i18n.T("Toto upozornění žádné akce nemá."))
		}
		if tool := src.ActTools[action]; tool == "" || !c.May(ctx, tool) {
			return domain.ErrForbidden.WithMessage(i18n.T("Tuto akci u upozornění provést nemůžete."))
		}
		if err := src.Act(ctx, c, n, action); err != nil {
			return err
		}
	}
	_, err := seen(ctx, c, n.ID)
	return err
}

func seen(ctx context.Context, c *ops.Call, ids ...string) (int, error) {
	tag, err := c.Tx.Exec(ctx, `UPDATE notices SET state='confirmed', confirmed_at=$2 WHERE id IN
		(SELECT id FROM notices WHERE id=ANY($1::uuid[]) AND state IN ('sent','missed','failed') ORDER BY id FOR UPDATE)`, ids, c.Now)
	if err != nil {
		return 0, err
	}
	_, err = c.Tx.Exec(ctx, `UPDATE deliveries SET state=CASE WHEN state='sent' THEN 'confirmed' ELSE 'failed' END, confirmed_at=$2, token_hash=NULL,
		error=CASE WHEN state='sent' THEN '' ELSE 'not_needed' END
		WHERE notice_id=ANY($1::uuid[]) AND state IN ('planned','sending','sent')`, ids, c.Now)
	return int(tag.RowsAffected()), err
}

type actIn struct {
	Action string `json:"action" desc:"Celé ID akce z události mobile_app_notification_action." max:"200"`
}

type acted struct {
	OK bool `json:"ok"`
}

var errAction = domain.ErrNotFound.WithMessage(i18n.T("Akce upozornění už neplatí. Otevřete Hub."))

// actByToken serves the button of a mobile notification. Home Assistant only
// carries the event; the token says whose notification it was and works once.
func actByToken(ctx context.Context, c *ops.Call, in actIn) (acted, error) {
	name, token, ok := strings.Cut(strings.TrimPrefix(in.Action, ActionPrefix), "_")
	if !ok || !strings.HasPrefix(in.Action, ActionPrefix) {
		return acted{}, errAction
	}
	hash := sha256.Sum256([]byte(token))
	// Two presses of one button go one after the other; the first uses it up.
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notice-act:'||encode($1,'hex'),0))`, hash[:]); err != nil {
		return acted{}, err
	}
	var noticeID, space string
	var version int
	err := c.Tx.QueryRow(ctx, `SELECT n.id::text, d.record_version, o.space_id::text FROM deliveries d
		JOIN notices n ON n.id=d.notice_id JOIN objects o ON o.id=n.object_id
		JOIN notify_devices v ON v.id::text=d.channel AND v.principal_id=n.principal_id AND v.verified_at IS NOT NULL
		WHERE d.token_hash=$1 AND d.token_expires>$2 AND d.at=n.at AND n.state='sent' AND o.version=d.record_version`, hash[:], c.Now).
		Scan(&noticeID, &version, &space)
	if errors.Is(err, pgx.ErrNoRows) {
		return acted{}, errAction
	}
	if err != nil {
		return acted{}, err
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+noticeColumns+` FROM notices n WHERE n.id=$1`, noticeID)
	if err != nil {
		return acted{}, err
	}
	n, err := pgx.CollectExactlyOneRow(rows, scanNotice)
	if err != nil {
		return acted{}, err
	}
	n.Version = version
	me, err := identity.Load(ctx, c.Tx, n.Recipient)
	if err != nil {
		return acted{}, errAction
	}
	// The phone, the reminder or the record may change while this waits for it.
	lock := sources[n.Kind].Lock
	if lock == nil {
		lock = func(ctx context.Context, c *ops.Call, objectID string) error {
			_, err := core.LockSystem(ctx, c, objectID)
			return err
		}
	}
	if err := lock(ctx, c.As(me), n.ObjectID); err != nil {
		return acted{}, errAction
	}
	var valid int
	if err := c.Tx.QueryRow(ctx, `SELECT 1 FROM deliveries d JOIN notices n ON n.id=d.notice_id JOIN objects o ON o.id=n.object_id
		JOIN notify_devices v ON v.id::text=d.channel AND v.principal_id=n.principal_id AND v.verified_at IS NOT NULL
		WHERE d.token_hash=$1 AND n.state='sent' AND d.at=n.at AND o.version=$2 FOR UPDATE OF n, d, v`, hash[:], version).Scan(&valid); err != nil {
		return acted{}, errAction
	}
	c.Touch(n.ObjectKind, n.ObjectID, space)
	if err := act(ctx, c.As(me), n, name); err != nil {
		return acted{}, err
	}
	// Also when the module put the same notice off instead of closing it.
	if _, err := c.Tx.Exec(ctx, `UPDATE deliveries SET token_hash=NULL WHERE token_hash=$1`, hash[:]); err != nil {
		return acted{}, err
	}
	return acted{true}, nil
}

// Device is a phone of the caller.
type Device struct {
	ID       string `json:"id"`
	Service  string `json:"service"`
	Name     string `json:"name"`
	Verified bool   `json:"verified"`
}

// Setup is the caller's own notification settings.
type Setup struct {
	Settings
	Devices   []Device `json:"devices"`
	Available []string `json:"available"`         // phones known to Home Assistant, not yet added by the caller
	Problem   string   `json:"problem,omitempty"` // why phones cannot be offered
	// LinkNotice says beforehand that a message on the phone will have no link.
	LinkNotice string `json:"link_notice,omitempty"`
	// LateMinutes is set for the owner only, who chooses it for the household.
	LateMinutes int `json:"late_minutes,omitempty"`
}

func setup(ctx context.Context, c *ops.Call, _ struct{}) (Setup, error) {
	s, err := settingsOf(ctx, c, c.ID.Principal.ID)
	out := Setup{Settings: s, Devices: []Device{}, Available: []string{}}
	if err != nil {
		return out, err
	}
	if connect.LocalOnly(c.Env.BaseURL) {
		out.LinkNotice = localLink
	}
	if isOwner(c) {
		limit, err := lateLimit(ctx, c.Tx)
		if err != nil {
			return out, err
		}
		out.LateMinutes = int(limit / time.Minute)
	}
	rows, err := c.Tx.Query(ctx, `SELECT id::text, service, name, verified_at IS NOT NULL FROM notify_devices WHERE principal_id=$1 ORDER BY name`, c.ID.Principal.ID)
	if err != nil {
		return out, err
	}
	if out.Devices, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Device]); err != nil {
		return out, err
	}
	if c.Env.Push == nil {
		out.Problem = i18n.T("Home Assistant není připojený, upozornění zůstanou ve schránce Hubu.")
		return out, nil
	}
	phones, err := c.Env.Push.PushServices(ctx)
	if err != nil {
		out.Problem = i18n.T("Home Assistant teď neodpovídá, telefony nejdou načíst.")
		return out, nil
	}
	for _, p := range phones.Services {
		if !slices.ContainsFunc(out.Devices, func(d Device) bool { return d.Service == p }) {
			out.Available = append(out.Available, p)
		}
	}
	return out, nil
}

var clock = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

func setSettings(ctx context.Context, c *ops.Call, in Settings) (Setup, error) {
	if !clock.MatchString(in.QuietFrom) || !clock.MatchString(in.QuietTo) {
		return Setup{}, domain.ErrInvalid.WithMessage(i18n.T("Tiché hodiny napište jako HH:MM."))
	}
	if err := core.SetPreference(ctx, c, "notify", in); err != nil {
		return Setup{}, err
	}
	return setup(ctx, c, struct{}{})
}

func isOwner(c *ops.Call) bool {
	return c.ID.Principal.IsOwner && c.ID.Principal.Profile == domain.ProfileAdult
}

type lateIn struct {
	Minutes int `json:"minutes" desc:"Po kolika minutách od svého času se zpožděné upozornění už jen ukáže jako zmeškané." min:"5" max:"10080"`
}

func setLate(ctx context.Context, c *ops.Call, in lateIn) (Setup, error) {
	if !isOwner(c) {
		return Setup{}, domain.ErrForbidden.WithMessage(i18n.T("Toto nastavuje jen vlastník domácnosti."))
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO settings(key,value) VALUES($1,to_jsonb($2::int))
		ON CONFLICT (key) DO UPDATE SET value=excluded.value`, lateKey, in.Minutes); err != nil {
		return Setup{}, err
	}
	c.Touch("setting", lateKey, "")
	return setup(ctx, c, struct{}{})
}

type addIn struct {
	Service string `json:"service" desc:"Služba telefonu v Home Assistantu, například mobile_app_telefon." max:"120"`
	Name    string `json:"name,omitempty" desc:"Jak telefonu říkáte." max:"60"`
}

const (
	codeFor   = 15 * time.Minute
	codeTries = 5
)

// addDevice sends a code to the phone. Only who reads it there can finish, so
// nobody's reminders go to a phone chosen by mistake.
func addDevice(ctx context.Context, c *ops.Call, in addIn) (Device, error) {
	if c.Env.Push == nil {
		return Device{}, domain.ErrUnavailable.WithMessage(i18n.T("Home Assistant není připojený."))
	}
	phones, err := c.Env.Push.PushServices(ctx)
	if err != nil {
		return Device{}, domain.ErrUnavailable.WithMessage(i18n.T("Home Assistant teď neodpovídá. Zkuste to za chvíli."))
	}
	if !slices.Contains(phones.Services, in.Service) {
		return Device{}, domain.ErrInvalid.WithMessage(i18n.T("Takový telefon Home Assistant nezná. Nainstalujte v něm aplikaci Home Assistant a přihlaste se."))
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = strings.ReplaceAll(strings.TrimPrefix(in.Service, "mobile_app_"), "_", " ")
	}
	v, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return Device{}, err
	}
	code := fmt.Sprintf("%06d", v)
	d := Device{Service: in.Service, Name: name}
	hash := sha256.Sum256([]byte(code))
	// A phone already confirmed stays confirmed until the new code is entered, but
	// not when another Home Assistant is connected now.
	if err := c.Tx.QueryRow(ctx, `INSERT INTO notify_devices(principal_id,service,name,code_hash,code_expires,created_at,instance) VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (principal_id,service) DO UPDATE SET name=excluded.name, code_hash=excluded.code_hash, code_expires=excluded.code_expires, code_tries=0,
			verified_at=CASE WHEN notify_devices.instance=excluded.instance THEN notify_devices.verified_at END, instance=excluded.instance
		RETURNING id::text, verified_at IS NOT NULL`, c.ID.Principal.ID, in.Service, name, hash[:], c.Now.Add(codeFor), c.Now, phones.Instance).Scan(&d.ID, &d.Verified); err != nil {
		return Device{}, err
	}
	if err := c.Env.Push.Push(ctx, ops.PushMessage{Instance: phones.Instance, Service: in.Service, Title: generalTitle, Body: i18n.T("Ověřovací kód telefonu: ") + code, Tag: "familyhub-code"}); err != nil {
		return Device{}, domain.ErrUnavailable.WithMessage(i18n.T("Zkušební zprávu se nepodařilo odeslat. Zkontrolujte aplikaci v telefonu."))
	}
	return d, nil
}

type verifyIn struct {
	ID   string `json:"id" desc:"ID telefonu."`
	Code string `json:"code" desc:"Šestimístný kód, který na telefon přišel." max:"12"`
}

// Verified says whether the code was right. A wrong one is an answer and not an
// error, so that the counted attempt is stored.
type Verified struct {
	Verified bool   `json:"verified"`
	Problem  string `json:"problem,omitempty"`
}

func verifyDevice(ctx context.Context, c *ops.Call, in verifyIn) (Verified, error) {
	if !core.ValidID(in.ID) {
		return Verified{}, domain.ErrNotFound
	}
	var hash []byte
	var expires *time.Time
	var tries int
	err := c.Tx.QueryRow(ctx, `UPDATE notify_devices SET code_tries=code_tries+1 WHERE id=$1 AND principal_id=$2 RETURNING code_hash, code_expires, code_tries`,
		in.ID, c.ID.Principal.ID).Scan(&hash, &expires, &tries)
	if errors.Is(err, pgx.ErrNoRows) {
		return Verified{}, domain.ErrNotFound
	}
	if err != nil {
		return Verified{}, err
	}
	if hash == nil || expires == nil || expires.Before(c.Now) || tries > codeTries {
		return Verified{Problem: i18n.T("Kód už neplatí. Přidejte telefon znovu, přijde nový.")}, nil
	}
	got := sha256.Sum256([]byte(strings.TrimSpace(in.Code)))
	if subtle.ConstantTimeCompare(got[:], hash) != 1 {
		return Verified{Problem: i18n.T("Kód nesouhlasí.")}, nil
	}
	_, err = c.Tx.Exec(ctx, `UPDATE notify_devices SET verified_at=$2, code_hash=NULL, code_expires=NULL WHERE id=$1`, in.ID, c.Now)
	return Verified{Verified: true}, err
}

type idIn struct {
	ID string `json:"id" desc:"ID telefonu."`
}

func removeDevice(ctx context.Context, c *ops.Call, in idIn) (acted, error) {
	if !core.ValidID(in.ID) {
		return acted{}, domain.ErrNotFound
	}
	tag, err := c.Tx.Exec(ctx, `DELETE FROM notify_devices WHERE id=$1 AND principal_id=$2`, in.ID, c.ID.Principal.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = domain.ErrNotFound
	}
	return acted{err == nil}, err
}

// Ops of reminders. They are always on, as the planner serves every module.
func Ops() []ops.Op {
	self := func(m ops.Meta) ops.Meta { m.SelfOnly = true; return m }
	return []ops.Op{
		ops.Define(ops.Meta{Name: "notice_list", Title: i18n.T("Moje upozornění"), Route: "GET /v1/notices", Kind: ops.Read, Profiles: ops.People,
			Description: i18n.T("Doručená a zmeškaná upozornění přihlášeného. Co teprve čeká, ukáže agenda_get.")}, list),
		ops.Define(ops.Meta{Name: "notice_confirm", Title: i18n.T("Vyřídit upozornění"), Route: "POST /v1/notices/confirm", Kind: ops.Change, Profiles: ops.People,
			Description: i18n.T("Označí upozornění za přečtené, nebo provede jeho akci (hotovo, odložit o 15 minut).")}, confirm),
		ops.Define(ops.Meta{Name: "notice_act", Title: i18n.T("Akce z telefonu"), Route: "POST /v1/notices/act", Kind: ops.Change, Profiles: []domain.Profile{domain.ProfilePanel},
			Description: i18n.T("Předá Hubu stisk tlačítka v mobilním upozornění. Volá ji jen integrace v Home Assistantu.")}, actByToken),
		ops.Define(self(ops.Meta{Name: "notify_setup", Title: i18n.T("Nastavení upozornění"), Route: "GET /v1/notify", Kind: ops.Read, Profiles: ops.People,
			Description: i18n.T("Vrátí tiché hodiny a telefony přihlášeného, i ty, které jde přidat.")}), setup),
		ops.Define(self(ops.Meta{Name: "notify_settings", Title: i18n.T("Tiché hodiny"), Route: "PUT /v1/notify", Kind: ops.Change, Profiles: ops.People,
			Description: i18n.T("Nastaví tiché hodiny. Čas, který si někdo zvolil přesně, neposouvají.")}), setSettings),
		ops.Define(self(ops.Meta{Name: "notify_late_set", Title: i18n.T("Kdy je upozornění zmeškané"), Route: "PUT /v1/notify/late", Kind: ops.Change, Profiles: ops.Adults,
			Description: i18n.T("Pro celou domácnost nastaví, po jaké době se opožděné upozornění už neposílá. Jen vlastník.")}), setLate),
		ops.Define(self(ops.Meta{Name: "notify_device_add", Title: i18n.T("Přidat telefon"), Route: "POST /v1/notify/devices", Kind: ops.Change, Profiles: ops.People,
			Description: i18n.T("Pošle na vybraný telefon ověřovací kód. Teprve po jeho zadání bude telefon dostávat upozornění.")}), addDevice),
		ops.Define(self(ops.Meta{Name: "notify_device_verify", Title: i18n.T("Ověřit telefon"), Route: "POST /v1/notify/devices/{id}/verify", Kind: ops.Change, Profiles: ops.People,
			Description: i18n.T("Potvrdí telefon přihlášeného šestimístným kódem, který na něj přišel.")}), verifyDevice),
		ops.Define(self(ops.Meta{Name: "notify_device_remove", Title: i18n.T("Odebrat telefon"), Route: "DELETE /v1/notify/devices/{id}", Kind: ops.Withdraw, Profiles: ops.People,
			Description: i18n.T("Odebere telefon přihlášeného, přestane dostávat upozornění.")}), removeDevice),
	}
}
