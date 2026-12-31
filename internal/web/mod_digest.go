package web

import (
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"familyhub/internal/digest"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

func init() {
	registerModule(webModule{
		Key: domain.ModDigest, Href: "/digest", Label: i18n.T("Přehled"), Tool: "digest_get", Order: 5,
		Pages: []string{"digest_show", "digest_settings"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /digest", u.digestPage)
			on("GET /digest/settings", u.digestSettings)
			on("POST /digest/settings", u.digestSave)
			// Where a reminder leads.
			on("GET /digest/{id}", func(w http.ResponseWriter, r *http.Request, _ *domain.Identity) { redirect(w, r, "/digest") })
		},
		Today: digestToday,
	})
}

// digestToday only points to the digest: the rest of the page says the same
// things already, and putting it together asks Home Assistant.
func digestToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	card := &todayCard{Title: i18n.T("Ranní přehled"), Href: "/digest", Items: []todayItem{{Text: i18n.T("Co nás dnes čeká?"), Href: "/digest"}}}
	// A panel, the voice or an account without the settings only get the link.
	if !u.cfg.Modules.May(r.Context(), id, "digest_settings_get") {
		return card, nil
	}
	s, err := ops.Run[digest.Saved](r.Context(), u.cfg.Modules, id, "digest_settings_get", map[string]any{})
	// Taken away since the check: the link alone, not a failed page.
	if err != nil && domain.AsError(err).Code == domain.ErrForbidden.Code {
		return card, nil
	}
	if err != nil {
		return nil, err
	}
	card.Items[0].Meta = i18n.T("neposílá se")
	if s.Enabled {
		card.Items[0].Meta = i18n.T("posílá se v ") + s.Time
	}
	return card, nil
}

type digestView struct {
	D      digest.Digest
	Family bool
}

func (u *UI) digestPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := digestView{Family: r.URL.Query().Get("audience") == digest.Family}
	in := map[string]any{}
	if v.Family {
		in["audience"] = digest.Family
	}
	var err error
	if v.D, err = ops.Run[digest.Digest](r.Context(), u.cfg.Modules, id, "digest_get", in); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "digest_show", i18n.T("Co nás dnes čeká"), domain.ModDigest, v)
}

type digestChoice struct {
	Value, Label string
	On           bool
}

type digestSettingsView struct {
	S              digest.Saved
	Days, Sections []digestChoice
	Weather        []digestChoice
}

var digestDays = []string{i18n.T("pondělí"), i18n.T("úterý"), i18n.T("středa"), i18n.T("čtvrtek"), i18n.T("pátek"), i18n.T("sobota"), i18n.T("neděle")}

func (u *UI) digestSettings(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	s, err := ops.Run[digest.Saved](r.Context(), u.cfg.Modules, id, "digest_settings_get", map[string]any{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := digestSettingsView{S: s}
	for i, name := range digestDays {
		v.Days = append(v.Days, digestChoice{strconv.Itoa(i + 1), name, slices.Contains(s.Days, i+1)})
	}
	for _, x := range digest.Sections {
		v.Sections = append(v.Sections, digestChoice{x.Key, x.Name, slices.Contains(s.Sections, x.Key)})
	}
	// Without Home Assistant, or the right to read it, there is no choice of
	// weather and the rest can still be set.
	if home := u.cfg.Modules.Env.Home; home != nil && id.CanUseTool(domain.ToolHomeRead) {
		list, err := home.Aliases(r.Context(), id)
		if err != nil {
			slog.WarnContext(r.Context(), "digest: aliases of home assistant", "code", domain.AsError(err).Code)
		}
		for _, a := range list {
			v.Weather = append(v.Weather, digestChoice{a.Alias, a.Label, a.Alias == s.Weather})
		}
		if s.Weather != "" && !slices.ContainsFunc(list, func(a domain.HomeState) bool { return a.Alias == s.Weather }) {
			v.Weather = append(v.Weather, digestChoice{s.Weather, i18n.T("ponechat uloženou hodnotu ") + s.Weather + i18n.T(" (teď nedostupná)"), true})
		}
	}
	u.render(w, r, id, http.StatusOK, "digest_settings", i18n.T("Nastavení přehledu"), domain.ModDigest, v)
}

func (u *UI) digestSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var days []int
	for _, s := range r.PostForm["day"] {
		n, _ := strconv.Atoi(s)
		days = append(days, n)
	}
	sections := r.PostForm["section"]
	if len(days) == 0 || len(sections) == 0 {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Vyberte aspoň jeden den a jednu část.")))
		return
	}
	in := map[string]any{"enabled": r.PostFormValue("enabled") == "1", "days": days, "sections": sections,
		"time": formText(r, "time"), "channel": r.PostFormValue("channel")}
	// Without the field, such as with no Home Assistant, the choice stays.
	// The page may be an old one, so only another choice than it showed is sent.
	if r.PostForm.Has("weather") && r.PostFormValue("weather") != r.PostFormValue("weather_was") {
		in["weather_alias"] = r.PostFormValue("weather")
	}
	_, err := ops.Run[digest.Saved](r.Context(), u.cfg.Modules, id, "digest_settings_set", in)
	u.done(w, r, id, "/digest/settings", err)
}
