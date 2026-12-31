package web

import (
	"crypto/rand"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/pets"
)

func init() {
	registerModule(webModule{
		Key: domain.ModPets, Href: "/pets", Label: i18n.T("Zvířata"), Tool: "pet_list", Order: 70,
		Pages: []string{"pets_list", "pets_card"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /pets", u.petList)
			on("POST /pets", u.petCreate)
			on("GET /pets/{id}", u.petCard)
			on("POST /pets/{id}", u.petUpdate)
			on("POST /pets/{id}/log", u.petLog)
			on("POST /pets/{id}/plans", u.petPlan)
			on("POST /pets/{id}/terms", u.petTerm)
			on("POST /pets/{id}/stock", u.petStock)
			on("POST /pets/records/{id}/remove", u.petRemove("pet_log_remove"))
			on("POST /pets/plans/{id}/remove", u.petRemove("pet_plan_remove"))
			// Search leads here with the id of a record or a plan.
			on("GET /pets/record/{id}", u.petRecord)
		},
		Today: petsToday,
	})
	flashes["pet_logged"] = i18n.T("Zapsáno.")
	flashes["pet_existing"] = i18n.T("Tohle už někdo zapsal, nic dalšího se nezapsalo. Byla to další porce? Použijte „Porce navíc“.")
}

// petButton is one quick button of an animal's card.
type petButton struct{ Type, Part, Label string }

// isDog reads the species people write freely; only a dog is walked.
func isDog(species string) bool {
	return slices.ContainsFunc(strings.Fields(strings.ToLower(species)), func(w string) bool {
		return slices.Contains([]string{"pes", "pejsek", "fena", "fenka", "štěně", "dog", "puppy"}, strings.Trim(w, ",.()"))
	})
}

var petButtons = []petButton{
	{pets.Feeding, "morning", i18n.T("Snídaně")}, {pets.Feeding, "noon", i18n.T("Oběd")}, {pets.Feeding, "evening", i18n.T("Večeře")},
	{pets.Walk, "morning", i18n.T("Venčení ráno")}, {pets.Walk, "noon", i18n.T("Venčení v poledne")}, {pets.Walk, "evening", i18n.T("Venčení večer")},
}

func petsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	list, err := runOp[pets.List](u, r, id, "pet_list", map[string]any{})
	if err != nil || len(list.Items) == 0 {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Zvířata"), Href: "/pets"}
	for _, p := range list.Items {
		if len(p.Today) == 0 {
			card.Items = append(card.Items, todayItem{Text: p.Title, Meta: i18n.T("dnes zatím žádný záznam"), Href: "/pets/" + p.ID})
		}
		for _, s := range p.Today {
			row := todayItem{Text: p.Title + " – " + s.What, Href: "/pets/" + p.ID}
			switch s.State {
			case pets.Done:
				row.Meta, row.Tone = s.Who+", "+s.When, "good"
			case pets.Skipped:
				row.Meta = i18n.T("vynecháno")
			default:
				row.Meta = i18n.T("zatím bez záznamu")
				row.Action, row.ActionLabel = "/pets/"+p.ID+"/log", i18n.T("Hotovo")
				row.Fields = []field{{"type", s.Type}, {"part", s.Part}, {"day", u.today()}, {"back", "/today"}}
			}
			card.Items = append(card.Items, row)
		}
	}
	return card, nil
}

type petListView struct {
	Items []pets.ListItem
	May   bool
	Key   string
}

func (u *UI) petList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := runOp[pets.List](u, r, id, "pet_list", map[string]any{"archived": true})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "pets_list", i18n.T("Zvířata"), "pets", petListView{Items: list.Items, Key: "web-" + rand.Text(),
		May: u.cfg.Modules.May(r.Context(), id, "pet_create") && len(spaces(id, func(a domain.Access) bool {
			return a.Space.Kind == domain.SpaceFamily && a.CanWrite()
		})) > 0})
}

func (u *UI) petCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"name", "species"}, nil)
	u.send(w, r, id, "pet_create", args, err, "/pets")
}

type petCardView struct {
	Card    pets.Card
	Buttons []petButton
	Members []option
	Today   string
	Key     string
	Files   []core.File
}

func (u *UI) petCard(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showPet(w, r, id, http.StatusOK, "")
}

func (u *UI) showPet(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string) {
	card, err := runOp[pets.Card](u, r, id, "pet_get", map[string]any{"id": r.PathValue("id")})
	var files []core.File
	if err == nil {
		files, err = u.filesOf(r, id, card.ID)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	buttons := petButtons
	if !isDog(card.Species) {
		buttons = slices.DeleteFunc(slices.Clone(buttons), func(b petButton) bool { return b.Type == pets.Walk })
	}
	v := petCardView{Card: card, Buttons: buttons, Files: files, Today: u.today(), Key: "web-" + rand.Text()}
	u.renderProblem(w, r, id, status, "pets_card", card.Title, "pets", problem, v)
}

func petPage(r *http.Request) string { return "/pets/" + url.PathEscape(r.PathValue("id")) }

func (u *UI) petUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	args := map[string]any{"id": r.PathValue("id"), "version": version, "name": formText(r, "name"), "species": formText(r, "species"),
		"note": formText(r, "note"), "archived": r.PostFormValue("archived") == "1"}
	card, err := ops.Run[pets.Card](r.Context(), u.cfg.Modules, id, "pet_get", map[string]any{"id": r.PathValue("id")})
	if err == nil {
		onlyChanged(r, args, map[string]string{"name": oneLine(card.Title), "species": oneLine(card.Species), "note": card.Note})
	}
	u.send(w, r, id, "pet_update", args, err, petPage(r))
}

func (u *UI) petLog(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	// A button means the day of the page it was on, unless a day was chosen.
	if day := r.PostFormValue("day"); day != "" && day != u.today() && r.PostFormValue("at") == "" {
		u.showPet(w, r, id, http.StatusConflict, i18n.T("Stránka je z jiného dne, nic se nezapsalo. Zkontrolujte dnešní stav a stiskněte tlačítko znovu, nebo u jiného záznamu vyberte den."))
		return
	}
	args, err := formArgs(r, []string{"type", "part", "state", "at", "note"}, nil)
	var out pets.Logged
	if err == nil {
		args["pet"] = r.PathValue("id")
		args["extra"] = r.PostFormValue("extra") == "1"
		out, err = runOp[pets.Logged](u, r, id, "pet_log", args)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	back, msg := petPage(r), "pet_logged"
	if r.PostFormValue("back") == "/today" {
		back = "/today"
	}
	if out.Existing {
		msg = "pet_existing"
	}
	redirect(w, r, back+"?msg="+msg)
}

func (u *UI) petPlan(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"type", "part", "time"}, nil)
	if err == nil {
		args["pet"] = r.PathValue("id")
		repeat := map[string]any{"freq": formText(r, "freq")}
		if days := r.PostForm["weekdays"]; len(days) > 0 && formText(r, "freq") == "weekly" {
			repeat["weekdays"] = days
		}
		args["repeat"] = repeat
	}
	u.send(w, r, id, "pet_plan_create", args, err, petPage(r))
}

func (u *UI) petTerm(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"label", "date"}, []string{"remind_days"})
	if err == nil {
		args["pet"] = r.PathValue("id")
		args["remove"] = r.PostFormValue("remove") == "1"
	}
	u.send(w, r, id, "pet_term_set", args, err, petPage(r))
}

func (u *UI) petStock(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"name", "unit"}, []string{"quantity", "low_at"})
	if err == nil {
		args["pet"] = r.PathValue("id")
		args["remove"] = r.PostFormValue("remove") == "1"
	}
	u.send(w, r, id, "pet_stock_set", args, err, petPage(r))
}

// petRemove takes back a record or a plan and returns to the animal's page.
func (u *UI) petRemove(op string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		back := "/pets"
		if pet := r.PostFormValue("pet"); core.ValidID(pet) {
			back += "/" + pet
		}
		u.send(w, r, id, op, map[string]any{"id": r.PathValue("id"), "request_id": r.PostFormValue("request_id")}, nil, back)
	}
}

func (u *UI) petRecord(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	o, err := u.recordOf(r, id, "pet_get", r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/pets/"+url.PathEscape(o.ContainerID))
}
