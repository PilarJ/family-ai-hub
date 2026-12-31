package web

import (
	"crypto/rand"
	"net/http"
	"strconv"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/kids"
	"familyhub/internal/ops"
)

func init() {
	registerModule(webModule{
		Key: domain.ModKids, Href: "/kids", Label: i18n.T("Povinnosti"), Tool: "kids_board", Order: 72,
		Pages: []string{"kids_board", "kids_points"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /kids", u.kidsBoard)
			on("GET /kids/points", u.kidsPoints)
			on("POST /kids/points", u.kidsAdjust)
			on("POST /kids/tasks/{id}/done", u.kidsTick("kids_done"))
			on("POST /kids/tasks/{id}/undo", u.kidsTick("kids_undo"))
			on("POST /kids/tasks/{id}/approve", u.kidsApprove)
			on("POST /kids/chores", u.kidsChoreCreate)
			on("POST /kids/chores/{id}", u.kidsChoreUpdate)
			on("POST /kids/rewards", u.kidsRewardSave)
			on("POST /kids/rewards/{id}/request", u.kidsRequest)
			on("POST /kids/requests/{id}", u.kidsDecide)
			on("GET /kids/item/{id}", func(w http.ResponseWriter, r *http.Request, _ *domain.Identity) { redirect(w, r, "/kids") })
		},
		Today: kidsToday,
	})
	flashes["kids_done"] = i18n.T("Hotovo!")
	flashes["kids_waiting"] = i18n.T("Hotovo! Teď to zkontroluje rodič.")
	flashes["kids_asked"] = i18n.T("Poprosili jsme rodiče.")
	flashes["kids_rejected"] = i18n.T("Zamítnuto, body se nepřipsaly. Tohle splnění se znovu neotevírá.")
}

// recordOf loads the common row of a record for a redirect.
func (u *UI) recordOf(r *http.Request, id *domain.Identity, tool, objectID string) (o core.Object, err error) {
	err = u.cfg.Modules.Within(r.Context(), id, tool, "", ops.Read, func(c *ops.Call) (err error) {
		o, err = core.Load(r.Context(), c, "", objectID)
		return err
	})
	return o, err
}

func kidsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	b, err := runOp[kids.Board](u, r, id, "kids_board", map[string]any{})
	if err != nil {
		return nil, err
	}
	child := id.Principal.Profile == domain.ProfileChild
	card := &todayCard{Title: i18n.T("Povinnosti"), Href: "/kids", Empty: i18n.T("Dnes nic nezbývá.")}
	for _, ch := range b.Children {
		for _, k := range ch.Chores {
			if !child || k.State != kids.Todo {
				continue
			}
			card.Items = append(card.Items, todayItem{Text: k.Emoji + " " + k.Title, Href: "/kids", Action: "/kids/tasks/" + k.TaskID + "/done",
				ActionLabel: i18n.T("Hotovo"), Fields: []field{{"back", "/today"}}})
		}
	}
	for _, k := range b.Waiting {
		card.Items = append(card.Items, todayItem{Text: k.Emoji + " " + k.Title, Meta: i18n.T("čeká na schválení"), Href: "/kids", Tone: "warn",
			Action: "/kids/tasks/" + k.TaskID + "/approve", ActionLabel: i18n.T("Schválit"), Fields: []field{{"approve", "1"}, {"round", strconv.Itoa(k.Round)}, {"back", "/today"}}})
	}
	for _, q := range b.Requests {
		card.Items = append(card.Items, todayItem{Text: q.Child + i18n.T(" chce: ") + q.Reward, Meta: i18n.T("odměna"), Href: "/kids", Tone: "warn"})
	}
	if !child && len(card.Items) == 0 {
		return nil, nil
	}
	return card, nil
}

type kidsView struct {
	Board    kids.Board
	Child    bool // the big view of one child
	Parent   bool
	Icons    []kids.Icon
	Rewards  []kids.Icon
	Weekdays []option
	Today    string
	Key      string
}

func (u *UI) kidsBoard(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	b, err := runOp[kids.Board](u, r, id, "kids_board", map[string]any{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := kidsView{Board: b, Child: id.Principal.Profile == domain.ProfileChild, Today: u.today(), Key: "web-" + rand.Text(),
		Parent: id.Principal.Profile == domain.ProfileAdult && len(spaces(id, func(a domain.Access) bool {
			return a.Space.Kind == domain.SpaceFamily && a.CanWrite()
		})) > 0,
		Weekdays: []option{{"mo", "po"}, {"tu", i18n.T("út")}, {"we", "st"}, {"th", i18n.T("čt")}, {"fr", i18n.T("pá")}, {"sa", "so"}, {"su", "ne"}}}
	if i18n.English {
		for i := range v.Weekdays { // Monday first
			v.Weekdays[i].Label = time.Weekday((i + 1) % 7).String()[:3]
		}
	}
	for _, i := range kids.Icons {
		switch i.Key {
		case "gift", "icecream", "game", "movie", "book", "bike":
			v.Rewards = append(v.Rewards, i)
		default:
			v.Icons = append(v.Icons, i)
		}
	}
	v.Rewards = append(v.Rewards, kids.Icon{Key: "star", Emoji: "⭐", Label: i18n.T("jiné")})
	u.render(w, r, id, http.StatusOK, "kids_board", i18n.T("Povinnosti"), "kids", v)
}

func (u *UI) kidsPoints(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	h, err := runOp[kids.History](u, r, id, "kids_points", map[string]any{"child": r.URL.Query().Get("child")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "kids_points", i18n.T("Body – ")+h.Child, "kids", h)
}

func kidsBack(r *http.Request) string {
	if r.PostFormValue("back") == "/today" {
		return "/today"
	}
	return "/kids"
}

func (u *UI) kidsTick(op string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		t, err := runOp[kids.Ticked](u, r, id, op, map[string]any{"id": r.PathValue("id"), "request_id": r.PostFormValue("request_id")})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		msg := "saved"
		switch t.State {
		case kids.Finished:
			msg = "kids_done"
		case kids.Waiting:
			msg = "kids_waiting"
		}
		redirect(w, r, kidsBack(r)+"?msg="+msg)
	}
}

func (u *UI) kidsApprove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	round, _ := strconv.Atoi(r.PostFormValue("round")) // a missing one is refused by the operation
	t, err := runOp[kids.Ticked](u, r, id, "kids_approve", map[string]any{"id": r.PathValue("id"), "approve": r.PostFormValue("approve") == "1", "round": round,
		"request_id": r.PostFormValue("request_id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	msg := "saved"
	if t.State == kids.Rejected {
		msg = "kids_rejected"
	}
	redirect(w, r, kidsBack(r)+"?msg="+msg)
}

func (u *UI) kidsChoreCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"title", "icon", "due"}, []string{"points"})
	if err == nil {
		args["children"] = append([]string{}, r.PostForm["child"]...)
		args["together"] = r.PostFormValue("together") == "1"
		args["approval"] = r.PostFormValue("approval") == "1"
		if freq := formText(r, "freq"); freq != "" {
			repeat := map[string]any{"freq": freq}
			if days := r.PostForm["weekdays"]; len(days) > 0 && freq == "weekly" {
				repeat["weekdays"] = days
			}
			args["repeat"] = repeat
		}
	}
	u.send(w, r, id, "kids_chore_create", args, err, "/kids")
}

func (u *UI) kidsChoreUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	points, err := strconv.Atoi(formText(r, "points"))
	if err != nil {
		err = domain.ErrInvalid.WithMessage(i18n.T("Body napište číslem."))
	}
	args := map[string]any{"id": r.PathValue("id"), "version": version, "title": formText(r, "title"), "points": points,
		"approval": r.PostFormValue("approval") == "1"}
	if r.PostFormValue("end") == "1" {
		args["active"] = false
	}
	if err == nil {
		var board kids.Board
		if board, err = ops.Run[kids.Board](r.Context(), u.cfg.Modules, id, "kids_board", map[string]any{}); err == nil {
			for _, c := range board.Chores {
				if c.ID == r.PathValue("id") {
					storedLine(r, args, "title", c.Title)
				}
			}
		}
	}
	u.send(w, r, id, "kids_chore_update", args, err, "/kids")
}

func (u *UI) kidsRewardSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"id", "title", "icon"}, []string{"price", "version"})
	if err == nil {
		args["retired"] = r.PostFormValue("retired") == "1"
	}
	if err == nil && r.PostFormValue("id") != "" {
		var board kids.Board
		if board, err = ops.Run[kids.Board](r.Context(), u.cfg.Modules, id, "kids_board", map[string]any{}); err == nil {
			for _, x := range board.Rewards {
				if x.ID == r.PostFormValue("id") {
					storedLine(r, args, "title", x.Title)
				}
			}
		}
	}
	u.send(w, r, id, "kids_reward_save", args, err, "/kids")
}

func (u *UI) kidsRequest(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_, err := runOp[kids.Asked](u, r, id, "kids_reward_request",
		map[string]any{"id": r.PathValue("id"), "request_id": r.PostFormValue("request_id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/kids?msg=kids_asked")
}

func (u *UI) kidsDecide(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.send(w, r, id, "kids_reward_decide", map[string]any{"id": r.PathValue("id"), "approve": r.PostFormValue("approve") == "1",
		"request_id": r.PostFormValue("request_id")}, nil, "/kids")
}

func (u *UI) kidsAdjust(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"child", "reason"}, []string{"delta"})
	u.send(w, r, id, "kids_points_adjust", args, err, "/kids")
}
