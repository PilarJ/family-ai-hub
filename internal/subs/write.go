package subs

import (
	"context"
	"math"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

// CreateIn are the parameters of a new subscription.
type CreateIn struct {
	Service     string  `json:"service" desc:"Název služby nebo platby, například Netflix nebo doména example.cz." max:"300"`
	Amount      float64 `json:"amount" desc:"Částka jedné platby v měně currency, nejvýš dvě desetinná místa." min:"0" max:"100000000"`
	Currency    string  `json:"currency,omitempty" desc:"Třípísmenný kód měny, výchozí CZK." max:"3"`
	Period      string  `json:"period" desc:"Jak často se platí." enum:"weekly,monthly,quarterly,half_year,yearly"`
	NextPayment string  `json:"next_payment,omitempty" desc:"Den nejbližší (nebo kterékoli minulé) platby RRRR-MM-DD; od něj se počítají další. Smí chybět jen se zkušebním obdobím, pak je to den po trial_end." max:"10"`
	Space       string  `json:"space,omitempty" desc:"Kdo to uvidí: slug z whoami. Bez něj je soukromé."`
	Owner       string  `json:"owner,omitempty" desc:"Kdo službu spravuje a dostává upozornění (jméno člověka s přístupem, me = já). Výchozí já."`
	Category    string  `json:"category,omitempty" desc:"family = rodinná služba, ai = AI nástroj, hosting, domain = doména, other (výchozí)." enum:"family,ai,hosting,domain,other"`
	AutoRenew   *bool   `json:"auto_renew,omitempty" desc:"Obnovuje se samo (výchozí ano). false = platí se ručně."`
	TrialEnd    string  `json:"trial_end,omitempty" desc:"Poslední den bezplatného zkušebního období RRRR-MM-DD." max:"10"`
	CancelBy    string  `json:"cancel_by,omitempty" desc:"Poslední den, kdy jde zrušit před nejbližší platbou, RRRR-MM-DD. Stejný předstih platí i pro další platby." max:"10"`
	RemindDays  *int    `json:"remind_days,omitempty" desc:"Kolik dní před posledním dnem pro zrušení a koncem zkušebního období upozornit, výchozí 7. Upozorní se i v ten den." min:"0" max:"365"`
	URL         string  `json:"manage_url,omitempty" desc:"Odkaz na správu služby (https)." max:"500"`
	Note        string  `json:"note,omitempty" desc:"Poznámka. Nepiš sem hesla ani čísla karet." max:"2000"`
	Quiet       bool    `json:"quiet,omitempty" desc:"Nikdy neukazovat na panelu ani hlasem."`
}

// UpdateIn changes a subscription; what is left out stays.
type UpdateIn struct {
	ID          string  `json:"id" desc:"ID předplatného."`
	Version     int     `json:"version,omitempty" desc:"Verze, kterou jsi viděl."`
	Service     *string `json:"service,omitempty" desc:"Nový název." max:"300"`
	Owner       *string `json:"owner,omitempty" desc:"Kdo službu spravuje." max:"100"`
	Category    *string `json:"category,omitempty" desc:"Druh." enum:"family,ai,hosting,domain,other"`
	Period      *string `json:"period,omitempty" desc:"Jak často se platí." enum:"weekly,monthly,quarterly,half_year,yearly"`
	NextPayment *string `json:"next_payment,omitempty" desc:"Nový den nejbližší platby RRRR-MM-DD." max:"10"`
	AutoRenew   *bool   `json:"auto_renew,omitempty" desc:"Obnovuje se samo."`
	TrialEnd    *string `json:"trial_end,omitempty" desc:"Konec zkušebního období RRRR-MM-DD, prázdné = žádné." max:"10"`
	CancelBy    *string `json:"cancel_by,omitempty" desc:"Poslední den pro zrušení před nejbližší platbou, prázdné = neevidovat." max:"10"`
	RemindDays  *int    `json:"remind_days,omitempty" desc:"Kolik dní předem upozornit." min:"0" max:"365"`
	URL         *string `json:"manage_url,omitempty" desc:"Odkaz na správu, prázdné = žádný." max:"500"`
	Note        *string `json:"note,omitempty" desc:"Poznámka." max:"2000"`
	Quiet       *bool   `json:"quiet,omitempty" desc:"Nikdy neukazovat na panelu ani hlasem."`
}

// PriceIn changes the price from a day on.
type PriceIn struct {
	ID       string  `json:"id" desc:"ID předplatného."`
	Version  int     `json:"version,omitempty" desc:"Verze, kterou jsi viděl."`
	Amount   float64 `json:"amount" desc:"Nová částka jedné platby." min:"0" max:"100000000"`
	Currency string  `json:"currency,omitempty" desc:"Jen když se mění i měna." max:"3"`
	From     string  `json:"from" desc:"Od kterého dne nová cena platí, RRRR-MM-DD. Platby před ním zůstanou za starou cenu." max:"10"`
}

// PauseIn pauses, resumes or ends.
type PauseIn struct {
	ID          string `json:"id" desc:"ID předplatného."`
	Version     int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl."`
	On          string `json:"on,omitempty" desc:"Od kterého dne RRRR-MM-DD, výchozí dnes. U ukončení první den, kdy už se neplatí." max:"10"`
	NextPayment string `json:"next_payment,omitempty" desc:"Jen u obnovení: nový den nejbližší platby, když se posunul." max:"10"`
}

func day(value, field string) (recur.Date, error) {
	d, err := recur.ParseDate(value)
	if err != nil || d.Year < 1990 || d.Year > 2200 {
		return d, domain.ErrInvalid.WithMessage(i18n.T("Pole ") + field + i18n.T(": datum napište jako RRRR-MM-DD."))
	}
	return d, nil
}

func minor(amount float64) (int64, error) {
	m := math.Round(amount * 100)
	if amount < 0 || math.Abs(amount*100-m) > 1e-4 {
		return 0, domain.ErrInvalid.WithMessage(i18n.T("Částka může mít nejvýš dvě desetinná místa a nesmí být záporná."))
	}
	return int64(m), nil
}

func currency(code, otherwise string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return otherwise, nil
	}
	if len(code) != 3 || strings.ContainsFunc(code, func(r rune) bool { return r < 'A' || r > 'Z' }) {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Měnu napište třemi písmeny, například CZK nebo EUR."))
	}
	return code, nil
}

func link(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || utf8.RuneCountInString(raw) > 500 {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Odkaz na správu musí začínat https:// (nebo http://) a nesmí obsahovat jméno ani heslo."))
	}
	return raw, nil
}

func interval(period string) (recur.Interval, error) {
	for _, p := range Periods {
		if p.Key == period {
			return p.Every, nil
		}
	}
	return recur.Interval{}, domain.ErrInvalid.WithMessage(i18n.T("Vyberte, jak často se platí."))
}

// cancelDays turns "the last day to cancel" into the distance from the payment
// it belongs to, so that it repeats with every further one.
func (s Sub) offset(cancelBy string, today recur.Date) (*int, error) {
	if cancelBy == "" {
		return nil, nil
	}
	by, err := day(cancelBy, "cancel_by")
	if err != nil {
		return nil, err
	}
	since := by
	if today.After(since) {
		since = today
	}
	payment, ok := s.next(since)
	if !ok {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Po posledním dni pro zrušení už žádná platba není."))
	}
	days := int(payment.In(utcZone).Sub(by.In(utcZone)).Hours() / 24)
	if days < 0 || days > 366 {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Poslední den pro zrušení musí být nejvýš rok před platbou."))
	}
	return &days, nil
}

// Create records a subscription.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Sub, error) {
	s := Sub{AutoRenew: in.AutoRenew == nil || *in.AutoRenew, Category: in.Category, Note: strings.TrimSpace(in.Note), RemindDays: 7}
	var err error
	if s.Category == "" {
		s.Category = "other"
	}
	if in.RemindDays != nil {
		s.RemindDays = *in.RemindDays
	}
	if s.every, err = interval(in.Period); err != nil {
		return s, err
	}
	p := price{}
	if p.Minor, err = minor(in.Amount); err != nil {
		return s, err
	}
	if p.Currency, err = currency(in.Currency, "CZK"); err != nil {
		return s, err
	}
	s.prices = []price{p}
	if in.TrialEnd != "" {
		d, err := day(in.TrialEnd, "trial_end")
		if err != nil {
			return s, err
		}
		s.TrialEnd = &d
	}
	switch {
	case in.NextPayment != "":
		if s.anchor, err = day(in.NextPayment, "next_payment"); err != nil {
			return s, err
		}
	case s.TrialEnd != nil:
		s.anchor = s.TrialEnd.AddDays(1)
	default:
		return s, domain.ErrInvalid.WithMessage(i18n.T("Zadejte den nejbližší platby (next_payment)."))
	}
	if s.URL, err = link(in.URL); err != nil {
		return s, err
	}
	if s.cancelDays, err = s.offset(in.CancelBy, recur.DateOf(c.Now, c.Location)); err != nil {
		return s, err
	}
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: in.Space, Title: in.Service, Body: s.Note, Quiet: in.Quiet})
	if err != nil {
		return s, err
	}
	s.OwnerID = c.ID.Principal.ID
	if in.Owner != "" {
		who, err := core.FindReader(ctx, c, o.SpaceID, in.Owner)
		if err != nil {
			return s, err
		}
		s.OwnerID = who.ID
	}
	s.ID = o.ID
	if _, err := c.Tx.Exec(ctx, `INSERT INTO subs(object_id,owner_id,category,note,url,period,anchor,auto_renew,trial_end,cancel_days,remind_days,prices)
		VALUES($1,$2,$3,$4,$5,$6,$7::text::date,$8,$9::text::date,$10,$11,$12)`,
		o.ID, s.OwnerID, s.Category, s.Note, s.URL, s.every, s.anchor.String(), s.AutoRenew, nullable(s.TrialEnd), s.cancelDays, s.RemindDays, s.prices); err != nil {
		return s, err
	}
	return planned(ctx, c, o.ID)
}

func nullable(d *recur.Date) *string {
	if d == nil || d.IsZero() {
		return nil
	}
	s := d.String()
	return &s
}

// planned reads the record back and writes the reminders it should have now.
func planned(ctx context.Context, c *ops.Call, id string) (Sub, error) {
	s, err := Get(ctx, c, id)
	if err != nil {
		return s, err
	}
	return s, plan(ctx, c, s)
}

// change locks a subscription, lets fn alter it and stores it with its history.
func change(ctx context.Context, c *ops.Call, id string, version int, action string, fn func(s *Sub, ch *core.Change) (map[string]any, error)) (Sub, error) {
	if _, err := core.LockWritable(ctx, c, Kind, id, version); err != nil {
		return Sub{}, err
	}
	s, err := Get(ctx, c, id)
	if err != nil {
		return s, err
	}
	var ch core.Change
	detail, err := fn(&s, &ch)
	if err != nil {
		return s, err
	}
	body := s.Note
	ch.Body = &body
	if _, err := c.Tx.Exec(ctx, `UPDATE subs SET owner_id=$2, category=$3, note=$4, url=$5, period=$6, anchor=$7::text::date, auto_renew=$8,
		trial_end=$9::text::date, cancel_days=$10, remind_days=$11, prices=$12, pauses=$13, ended_on=$14::text::date, history=$15 WHERE object_id=$1`,
		s.ID, s.OwnerID, s.Category, s.Note, s.URL, s.every, s.anchor.String(), s.AutoRenew, nullable(s.TrialEnd), s.cancelDays,
		s.RemindDays, s.prices, append([]pause{}, s.pauses...), nullable(&s.ended),
		append([]era{}, s.history...)); err != nil {
		return s, err
	}
	if err := core.Update(ctx, c, &s.Object, ch, action, detail); err != nil {
		return s, err
	}
	return planned(ctx, c, id)
}

// Update changes the facts of a subscription.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Sub, error) {
	today := recur.DateOf(c.Now, c.Location)
	return change(ctx, c, in.ID, in.Version, "updated", func(s *Sub, ch *core.Change) (map[string]any, error) {
		var err error
		was := *s // as it was shown: forms send back the computed days unchanged
		ch.Title, ch.Quiet = in.Service, in.Quiet
		if in.Category != nil && *in.Category != "" {
			s.Category = *in.Category
		}
		if in.Note != nil {
			s.Note = strings.TrimSpace(*in.Note)
		}
		if in.URL != nil {
			if s.URL, err = link(*in.URL); err != nil {
				return nil, err
			}
		}
		if in.AutoRenew != nil {
			s.AutoRenew = *in.AutoRenew
		}
		if in.RemindDays != nil {
			s.RemindDays = *in.RemindDays
		}
		if in.Owner != nil && *in.Owner != "" && *in.Owner != was.Owner {
			who, err := core.FindReader(ctx, c, s.SpaceID, *in.Owner)
			if err != nil {
				return nil, err
			}
			s.OwnerID = who.ID
		}
		if in.TrialEnd != nil {
			s.TrialEnd = nil
			if *in.TrialEnd != "" {
				d, err := day(*in.TrialEnd, "trial_end")
				if err != nil {
					return nil, err
				}
				s.TrialEnd = &d
			}
		}
		// The anchor moves only for another day than the one shown: saving
		// 28 February back would forget that the service is paid on the 29th.
		moved := false
		if in.NextPayment != nil && *in.NextPayment != "" && (was.NextPayment == nil || *in.NextPayment != was.NextPayment.String()) {
			if s.anchor, err = day(*in.NextPayment, "next_payment"); err != nil {
				return nil, err
			}
			moved = true
		}
		if in.Period != nil && *in.Period != "" && *in.Period != was.Period {
			if s.every, err = interval(*in.Period); err != nil {
				return nil, err
			}
			if !moved && was.NextPayment != nil {
				s.anchor = *was.NextPayment
			}
		}
		// The schedule first: the last day to cancel is measured to its payments.
		s.keepPast(was, today)
		if in.CancelBy != nil && (was.CancelBy == nil || *in.CancelBy != was.CancelBy.String()) {
			if s.cancelDays, err = s.offset(*in.CancelBy, today); err != nil {
				return nil, err
			}
		}
		return map[string]any{"anchor": s.anchor.String()}, nil
	})
}

// ChangePrice sets what is paid from a day on; earlier payments keep theirs.
func ChangePrice(ctx context.Context, c *ops.Call, in PriceIn) (Sub, error) {
	return change(ctx, c, in.ID, in.Version, "price", func(s *Sub, _ *core.Change) (map[string]any, error) {
		start, err := day(in.From, "from")
		if err != nil {
			return nil, err
		}
		p := price{From: start}
		if p.Minor, err = minor(in.Amount); err != nil {
			return nil, err
		}
		if p.Currency, err = currency(in.Currency, s.priceOn(start).Currency); err != nil {
			return nil, err
		}
		s.prices = slices.DeleteFunc(s.prices, func(x price) bool { return x.From == start })
		s.prices = append(s.prices, p)
		slices.SortStableFunc(s.prices, func(a, b price) int { return a.From.Compare(b.From) })
		if len(s.prices) > 200 {
			return nil, domain.ErrStateConflict.WithMessage(i18n.T("Historie cen je plná."))
		}
		return map[string]any{"from": start.String()}, nil
	})
}

func onDay(c *ops.Call, value string) (recur.Date, error) {
	if value == "" {
		return recur.DateOf(c.Now, c.Location), nil
	}
	return day(value, "on")
}

// Pause stops counting payments from a day on. Nothing is cancelled at the provider.
func Pause(ctx context.Context, c *ops.Call, in PauseIn) (Sub, error) {
	return change(ctx, c, in.ID, in.Version, "paused", func(s *Sub, _ *core.Change) (map[string]any, error) {
		on, err := onDay(c, in.On)
		if err != nil {
			return nil, err
		}
		if s.Status == Ended {
			return nil, domain.ErrStateConflict.WithMessage(i18n.T("Ukončené předplatné nejde pozastavit."))
		}
		if n := len(s.pauses); n > 0 && (s.pauses[n-1].To.IsZero() || on.Before(s.pauses[n-1].To)) {
			return nil, domain.ErrStateConflict.WithMessage(i18n.T("V té době už je pozastavené."))
		}
		s.pauses = append(s.pauses, pause{From: on})
		return map[string]any{"on": on.String()}, nil
	})
}

// stopped says there is a pause or an end to take back.
func (s Sub) stopped() bool {
	n := len(s.pauses)
	return n > 0 && s.pauses[n-1].To.IsZero() || !s.ended.IsZero()
}

// resume closes the pause and takes back the end on the given day. From that day
// on a payment given as next holds, also when the pause that is taken back was
// to begin only later.
func (s *Sub) resume(on, next recur.Date) {
	s.pauses = slices.Clone(s.pauses)
	if n := len(s.pauses); n > 0 && s.pauses[n-1].To.IsZero() {
		if s.pauses[n-1].From.Before(on) {
			s.pauses[n-1].To = on
		} else {
			s.pauses = s.pauses[:n-1] // nothing of it would have happened
		}
	}
	// The time between an end and the resume day was not paid for: it stays
	// so, like a pause, under the old and the new schedule, whatever pause was
	// planned on top. The pause that ends last stays the last one.
	if !s.ended.IsZero() && s.ended.Before(on) {
		s.pauses = append(s.pauses, pause{From: s.ended, To: on})
		slices.SortStableFunc(s.pauses, func(a, b pause) int { return a.To.Compare(b.To) })
	}
	s.ended = recur.Date{}
	was := *s
	if !next.IsZero() {
		s.anchor = next
	}
	s.keepPast(was, on)
}

// Resume ends a pause, or takes back an end.
func Resume(ctx context.Context, c *ops.Call, in PauseIn) (Sub, error) {
	return change(ctx, c, in.ID, in.Version, "resumed", func(s *Sub, _ *core.Change) (map[string]any, error) {
		on, err := onDay(c, in.On)
		if err != nil {
			return nil, err
		}
		if !s.stopped() {
			return nil, domain.ErrStateConflict.WithMessage(i18n.T("Předplatné není pozastavené ani ukončené."))
		}
		var next recur.Date
		if in.NextPayment != "" {
			if next, err = day(in.NextPayment, "next_payment"); err != nil {
				return nil, err
			}
		}
		s.resume(on, next)
		return map[string]any{"on": on.String()}, nil
	})
}

// End records that the subscription ends. The person cancels it with the
// provider; the Hub never does.
func End(ctx context.Context, c *ops.Call, in PauseIn) (Sub, error) {
	return change(ctx, c, in.ID, in.Version, "ended", func(s *Sub, _ *core.Change) (map[string]any, error) {
		on, err := onDay(c, in.On)
		if err != nil {
			return nil, err
		}
		s.ended = on // planned() keeps only the reminders of what is still charged
		return map[string]any{"on": on.String()}, nil
	})
}
