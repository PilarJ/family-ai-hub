package web

import (
	"cmp"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
	"familyhub/internal/ui"
)

func init() {
	registerModule(webModule{
		Key: domain.ModAssets, Href: "/assets", Label: i18n.T("Garáž a servis"), Tool: "asset_list", Order: 60,
		Pages: []string{"assets_list", "assets_card", "assets_log", "assets_plan"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /assets", u.assetList)
			on("POST /assets", u.assetCreate)
			on("GET /assets/{id}", u.assetCard)
			on("POST /assets/{id}", u.assetUpdate)
			on("POST /assets/{id}/service", u.assetService)
			on("POST /assets/{id}/readings", u.assetReading)
			on("POST /assets/{id}/plans", u.assetPlan)
			on("POST /assets/{id}/expiries", u.assetExpiry)
			on("GET /service/{id}", u.servicePage)
			on("POST /service/{id}", u.serviceUpdate)
			on("GET /plans/{id}", u.planPage)
			on("POST /plans/{id}", u.planUpdate)
		},
		Today: assetsToday,
	})
}

func assetsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	due, err := ops.Run[assets.Due](r.Context(), u.cfg.Modules, id, "asset_due", map[string]any{})
	if err != nil {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Garáž a servis"), Href: "/assets", Empty: i18n.T("Do 30 dní nic nečeká.")}
	for _, p := range due.Services {
		tone := ""
		if p.Condition == "due" {
			tone = "warn"
		}
		card.Items = append(card.Items, todayItem{Text: p.Work + " – " + p.Asset, Meta: p.Info, Href: "/assets/" + p.AssetID, Tone: tone})
	}
	for _, e := range due.Expiries {
		tone, meta := "warn", ui.InDays(e.Days)
		if e.Days < 0 {
			tone, meta = "bad", i18n.T("platnost skončila")
		}
		card.Items = append(card.Items, todayItem{Text: e.Name() + " – " + e.Asset, Meta: meta, Href: "/assets/" + e.AssetID, Tone: tone})
	}
	for _, p := range due.Unknown {
		card.Items = append(card.Items, todayItem{Text: p.Work + " – " + p.Asset, Meta: i18n.T("neznámý stav, doplňte údaj"), Href: "/assets/" + p.AssetID})
	}
	return card, nil
}

// formArgs takes the filled fields only; numbers may use a decimal comma.
func formArgs(r *http.Request, texts, numbers []string) (map[string]any, error) {
	args := map[string]any{}
	for _, name := range texts {
		if v := formText(r, name); v != "" {
			args[name] = v
		}
	}
	for _, name := range numbers {
		v := strings.NewReplacer(" ", "", ",", ".").Replace(formText(r, name))
		if v == "" {
			continue
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Číslo napište jen číslicemi."))
		}
		args[name] = n
	}
	if key := r.PostFormValue("request_id"); key != "" {
		args["request_id"] = key
	}
	return args, nil
}

// send runs a form as an operation and returns to a page.
func (u *UI) send(w http.ResponseWriter, r *http.Request, id *domain.Identity, op string, args map[string]any, err error, to string) {
	if err == nil {
		_, err = ops.Run[map[string]any](r.Context(), u.cfg.Modules, id, op, args)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, to+"?msg=saved")
}

// sensorChoices are the approved aliases of Home Assistant to choose from; the
// one bound now stays among them also when it is not offered any more.
func (u *UI) sensorChoices(r *http.Request, id *domain.Identity) (func(bound string) []option, error) {
	var approved []domain.HomeState
	if home := u.cfg.Modules.Home; home != nil {
		var err error
		if approved, err = home.Aliases(r.Context(), id); err != nil {
			return nil, err
		}
	}
	return func(bound string) []option {
		out := []option{{"", i18n.T("— nepřiřazeno —")}}
		known := bound == ""
		for _, a := range approved {
			out = append(out, option{a.Alias, a.Label + " (" + a.Alias + ")"})
			known = known || a.Alias == bound
		}
		if !known {
			out = append(out, option{bound, bound + i18n.T(" (teď nedostupné)")})
		}
		return out
	}, nil
}

type assetListView struct {
	// Sensors are empty when there is nothing to choose.
	Sensors []option
	Items   []assets.Asset
	Types   []option
	Spaces  []spaceOption
	May     bool
	Key     string
}

func (u *UI) assetList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := ops.Run[assets.List](r.Context(), u.cfg.Modules, id, "asset_list", map[string]any{"archived": true})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := assetListView{Items: list.Items, Key: "web-" + rand.Text(), May: u.cfg.Modules.May(r.Context(), id, "asset_create"),
		Spaces: spaces(id, func(a domain.Access) bool { return a.CanWrite() && a.Space.Kind != domain.SpaceWork })}
	choices, err := u.sensorChoices(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if o := choices(""); len(o) > 1 {
		v.Sensors = o
	}
	for _, t := range []string{"car", "bike", "boiler", "aircon", "water_heater", "pv", "appliance", "other"} {
		v.Types = append(v.Types, option{t, assets.TypeNames[t]})
	}
	u.render(w, r, id, http.StatusOK, "assets_list", i18n.T("Garáž a servis"), "assets", v)
}

func aliases(s string) []string {
	out := []string{}
	for _, a := range strings.Split(s, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

func (u *UI) assetCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"type", "name", "space", "plate", "vin", "make", "model", "odometer_alias", "hours_alias"}, []string{"year"})
	if err == nil {
		args["aliases"] = aliases(formText(r, "aliases"))
	}
	u.send(w, r, id, "asset_create", args, err, "/assets")
}

type assetCardView struct {
	Card    assets.Card
	Aliases string
	Today   string
	Key     string
	Files   []core.File
	// Reminds are addresses of the prefilled new task, one per expiry.
	Reminds []string
	// Km and Hours are the choices of the sensors; empty when there is nothing
	// to choose or to remove.
	Km, Hours []option
}

func (u *UI) filesOf(r *http.Request, id *domain.Identity, objectID string) ([]core.File, error) {
	var files []core.File
	err := u.cfg.Modules.Within(r.Context(), id, "record_files", "", ops.Read, func(c *ops.Call) (err error) {
		if _, err := core.Load(r.Context(), c, "", objectID); err != nil {
			return err
		}
		files, err = core.Files(r.Context(), c, objectID)
		return err
	})
	return files, err
}

func (u *UI) assetCard(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	card, err := ops.Run[assets.Card](r.Context(), u.cfg.Modules, id, "asset_get", map[string]any{"id": r.PathValue("id")})
	var files []core.File
	if err == nil {
		files, err = u.filesOf(r, id, card.ID)
	}
	var choices func(string) []option
	if err == nil {
		choices, err = u.sensorChoices(r, id)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := assetCardView{Card: card, Files: files,
		Aliases: strings.Join(card.Aliases, ", "), Today: u.today(), Key: "web-" + rand.Text(), Reminds: u.expiryReminds(r, id, card)}
	if o := choices(card.KmAlias); len(o) > 1 {
		v.Km = o
	}
	if o := choices(card.HoursAlias); len(o) > 1 {
		v.Hours = o
	}
	u.render(w, r, id, http.StatusOK, "assets_card", card.Title, "assets", v)
}

// expiryReminds is empty when the caller cannot add a task into the space of the
// asset. Nothing is created and no lead time is guessed.
func (u *UI) expiryReminds(r *http.Request, id *domain.Identity, card assets.Card) []string {
	if !u.cfg.Modules.May(r.Context(), id, "todo_create") ||
		!slices.ContainsFunc(taskSpaces(id), func(s spaceOption) bool { return s.Slug == card.Space }) {
		return nil
	}
	out := make([]string, len(card.Expiries))
	for i, e := range card.Expiries {
		q := url.Values{"title": {e.Name() + ": " + card.Title}, "date": {e.ValidTo.String()}, "space": {card.Space}, "about": {card.ID}}
		if card.Quiet {
			q.Set("quiet", "1")
		}
		out[i] = "/todos/new?" + q.Encode()
	}
	return out
}

func (u *UI) today() string {
	return u.cfg.Modules.Env.Now().In(u.cfg.Modules.Location).Format("2006-01-02")
}

func assetPage(r *http.Request) string { return "/assets/" + url.PathEscape(r.PathValue("id")) }

func (u *UI) assetUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	args := map[string]any{"id": r.PathValue("id"), "version": version, "name": formText(r, "name"), "aliases": aliases(formText(r, "aliases")),
		"plate": formText(r, "plate"), "vin": formText(r, "vin"), "archived": r.PostFormValue("archived") == "1"}
	// Only a choice the form offered is changed.
	for _, name := range []string{"odometer_alias", "hours_alias"} {
		if r.PostForm.Has(name) {
			args[name] = formText(r, name)
		}
	}
	card, err := ops.Run[assets.Card](r.Context(), u.cfg.Modules, id, "asset_get", map[string]any{"id": r.PathValue("id")})
	if err == nil {
		onlyChanged(r, args, map[string]string{"name": oneLine(card.Title), "aliases": oneLine(strings.Join(card.Aliases, ", ")),
			"plate": oneLine(card.Plate), "vin": oneLine(card.VIN)})
	}
	u.send(w, r, id, "asset_update", args, err, assetPage(r))
}

var logTexts = []string{"work", "done_on", "done_by", "part", "currency", "note"}
var logNumbers = []string{"odometer", "hours", "amount"}

func (u *UI) assetService(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, logTexts, logNumbers)
	var saved assets.LogSaved
	if err == nil {
		args["asset"] = r.PathValue("id")
		if _, priced := args["amount"]; !priced {
			delete(args, "currency")
		}
		saved, err = ops.Run[assets.LogSaved](r.Context(), u.cfg.Modules, id, "service_log_create", args)
	}
	if err != nil || saved.Record == nil {
		u.send(w, r, id, "", nil, err, assetPage(r))
		return
	}
	redirect(w, r, "/service/"+saved.Record.ID+"?msg=saved")
}

func (u *UI) assetReading(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"metric", "date"}, []string{"value"})
	if err == nil {
		args["asset"] = r.PathValue("id")
	}
	u.send(w, r, id, "asset_reading_add", args, err, assetPage(r))
}

var planTexts = []string{"next_date"}
var planNumbers = []string{"every_months", "every_km", "next_km", "every_hours", "next_hours", "lead_days", "lead_km"}

func (u *UI) assetPlan(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, append([]string{"work", "last_done"}, planTexts...), planNumbers)
	if err == nil {
		args["asset"] = r.PathValue("id")
		if dates := aliases(formText(r, "fixed_dates")); len(dates) > 0 {
			args["fixed_dates"] = dates
		}
	}
	u.send(w, r, id, "maintenance_plan_create", args, err, assetPage(r))
}

func (u *UI) assetExpiry(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"kind", "label", "valid_to"}, nil)
	if err == nil {
		args["asset"] = r.PathValue("id")
		args["remove"] = r.PostFormValue("remove") == "1"
	}
	u.send(w, r, id, "asset_expiry_set", args, err, assetPage(r))
}

type serviceView struct {
	Log       assets.Log
	Revisions []assets.Revision
	Tasks     []todo.Todo
	Files     []core.File
	May       bool
}

func (u *UI) servicePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := ops.Run[assets.Logs](r.Context(), u.cfg.Modules, id, "service_log_list", map[string]any{"id": r.PathValue("id")})
	if err == nil && len(list.Items) != 1 {
		err = domain.ErrNotFound
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := serviceView{Log: list.Items[0], Revisions: list.Revisions}
	v.May = v.Log.Writable && u.cfg.Modules.May(r.Context(), id, "service_log_update")
	if v.Files, err = u.filesOf(r, id, v.Log.ID); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if v.May && v.Log.TodoID == "" && u.cfg.Modules.May(r.Context(), id, "todo_list") {
		tasks, err := ops.Run[todo.List](r.Context(), u.cfg.Modules, id, "todo_list", map[string]any{"about": v.Log.AssetID})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		v.Tasks = tasks.Items
	}
	u.render(w, r, id, http.StatusOK, "assets_log", v.Log.Title, "assets", v)
}

func (u *UI) serviceUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var args map[string]any
	var err error
	if task := r.PostFormValue("todo_id"); task != "" {
		args = map[string]any{"id": r.PathValue("id"), "todo_id": task, "request_id": r.PostFormValue("request_id")}
	} else if args, err = formArgs(r, logTexts, logNumbers); err == nil {
		args["id"] = r.PathValue("id")
		args["version"], _ = strconv.Atoi(r.PostFormValue("version"))
		// An emptied field of the form removes the value.
		clear := []string{}
		for _, name := range []string{"odometer", "hours", "amount", "done_by", "part", "note"} {
			if _, filled := args[name]; !filled {
				clear = append(clear, name)
			}
		}
		args["clear"] = clear
		if _, priced := args["amount"]; !priced {
			delete(args, "currency")
		}
		var list assets.Logs
		if list, err = ops.Run[assets.Logs](r.Context(), u.cfg.Modules, id, "service_log_list", map[string]any{"id": r.PathValue("id")}); err == nil && len(list.Items) == 1 {
			was := list.Items[0]
			onlyChanged(r, args, map[string]string{"work": oneLine(was.Work), "done_on": fmt.Sprint(was.DoneOn), "done_by": oneLine(was.DoneBy),
				"part": oneLine(was.Part), "odometer": was.OdometerText(), "hours": was.HoursText(), "note": was.Note})
			// The price and its currency are one value.
			price := map[string]any{"amount": true, "currency": true}
			onlyChanged(r, price, map[string]string{"amount": was.AmountText(), "currency": cmp.Or(was.Currency, "CZK")})
			if len(price) == 0 {
				delete(args, "amount")
				delete(args, "currency")
			}
		}
	}
	u.send(w, r, id, "service_log_update", args, err, "/service/"+url.PathEscape(r.PathValue("id")))
}

type planView struct {
	Plan  assets.Plan
	Fixed string
	May   bool
}

func (u *UI) planPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := ops.Run[assets.Plans](r.Context(), u.cfg.Modules, id, "maintenance_plan_list", map[string]any{"inactive": true})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, p := range list.Items {
		if p.ID == r.PathValue("id") {
			u.render(w, r, id, http.StatusOK, "assets_plan", p.Work, "assets", planView{Plan: p, Fixed: strings.Join(p.Rule.FixedDates, ", "),
				May: p.Writable && u.cfg.Modules.May(r.Context(), id, "maintenance_plan_update")})
			return
		}
	}
	u.fail(w, r, id, domain.ErrNotFound)
}

func (u *UI) planUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"work"}, nil)
	if err == nil {
		args["id"] = r.PathValue("id")
		args["version"], _ = strconv.Atoi(r.PostFormValue("version"))
		args["active"] = r.PostFormValue("active") == "1"
		// Only conditions the form changed are sent, so the others keep their term.
		for _, name := range append(append([]string{}, planNumbers...), "next_date", "fixed_dates") {
			v := formText(r, name)
			if v == formText(r, "was_"+name) {
				continue
			}
			switch name {
			case "next_date":
				args[name] = v
			case "fixed_dates":
				args[name] = aliases(v)
			default:
				n := 0
				if v != "" {
					if n, err = strconv.Atoi(v); err != nil {
						err = domain.ErrInvalid.WithMessage(i18n.T("Číslo napište jen číslicemi."))
					}
				}
				args[name] = n
			}
		}
	}
	u.send(w, r, id, "maintenance_plan_update", args, err, "/plans/"+url.PathEscape(r.PathValue("id")))
}
