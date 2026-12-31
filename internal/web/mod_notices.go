package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
)

// Reminders serve every module and are not switched on or off, so the page is
// gated by the operation that reads them.
func init() {
	registerModule(webModule{Key: "notices", Href: "/notices", Label: i18n.T("Upozornění"), Main: true, Tool: "notice_list", Order: 90,
		Pages: []string{"notices_list", "notices_settings"}, Routes: noticeRoutes, Badge: (*UI).noticeBadge})
	flashes["notice_done"] = i18n.T("Vyřízeno.")
	flashes["code_sent"] = i18n.T("Na telefon přišel šestimístný kód. Zadejte ho níže do 15 minut.")
	flashes["phone_ok"] = i18n.T("Telefon je ověřený, upozornění budou chodit i na něj.")
	flashes["phone_removed"] = i18n.T("Telefon je odebraný.")
}

func noticeRoutes(u *UI, on func(string, handler)) {
	on("GET /notices", u.noticesPage)
	on("POST /notices/confirm", u.noticeConfirmAll)
	on("POST /notices/{id}", u.noticeConfirm)
	on("GET /notices/settings", u.noticeSettings)
	on("POST /notices/settings", u.noticeQuiet)
	on("POST /notices/late", u.noticeLate)
	on("POST /notices/devices", u.deviceAdd)
	on("POST /notices/devices/{id}/verify", u.deviceVerify)
	on("POST /notices/devices/{id}/remove", u.deviceRemove)
}

var noticeStates = map[string]string{"sent": i18n.T("doručeno"), "missed": i18n.T("zmeškané"), "failed": i18n.T("nepodařilo se doručit"), "confirmed": i18n.T("vyřízeno"),
	"planned": i18n.T("čeká na odeslání"), "sending": i18n.T("odesílá se")}

type noticeRow struct {
	notify.InboxItem
	Label, Tone string
	Phones      []row
	Open        bool // not confirmed yet
}

type noticesView struct {
	Items     []noticeRow
	All, Open bool
}

func (u *UI) inbox(r *http.Request, id *domain.Identity, all bool) (notify.Inbox, error) {
	return runOp[notify.Inbox](u, r, id, "notice_list", map[string]any{"all": all})
}

func (u *UI) noticeBadge(r *http.Request, id *domain.Identity) (n int) {
	found, err := u.inbox(r, id, false)
	if err != nil {
		return 0 // the menu must not fail a page
	}
	return len(found.Items)
}

func (u *UI) noticesPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := noticesView{All: r.URL.Query().Get("all") == "1"}
	found, err := u.inbox(r, id, v.All)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, n := range found.Items {
		x := noticeRow{InboxItem: n, Label: label(noticeStates, n.State), Open: n.State != "confirmed"}
		if n.State == "missed" || n.State == "failed" {
			x.Tone = "bad"
		}
		for channel, state := range n.Channels {
			if channel == "hub" {
				channel = "Hub"
			}
			x.Phones = append(x.Phones, row{channel, label(noticeStates, state)})
		}
		slices.SortFunc(x.Phones, func(a, b row) int { return strings.Compare(a.Name, b.Name) })
		v.Open = v.Open || x.Open
		v.Items = append(v.Items, x)
	}
	u.render(w, r, id, http.StatusOK, "notices_list", i18n.T("Upozornění"), "notices", v)
}

func (u *UI) noticeRun(w http.ResponseWriter, r *http.Request, id *domain.Identity, args map[string]string, msg string) {
	if _, err := runOp[any](u, r, id, "notice_confirm", args); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/notices?msg="+msg)
}

func (u *UI) noticeConfirm(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.noticeRun(w, r, id, map[string]string{"id": r.PathValue("id"), "action": r.PostFormValue("action"),
		"request_id": r.PostFormValue("request_id")}, "notice_done")
}

func (u *UI) noticeConfirmAll(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	// One by one what the page listed; what has arrived since stays unread.
	for _, n := range r.PostForm["id"] {
		_, err := runOp[any](u, r, id, "notice_confirm",
			map[string]string{"id": n, "request_id": r.PostFormValue("request_id") + "-" + n})
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			u.fail(w, r, id, err)
			return
		}
	}
	redirect(w, r, "/notices?msg=notice_done")
}

// phoneName makes a readable name out of the Home Assistant service.
func phoneName(service string) string {
	return strings.ReplaceAll(strings.TrimPrefix(service, "mobile_app_"), "_", " ")
}

type noticeSettingsView struct {
	S      notify.Setup
	Phones []option // offered by Home Assistant
	Owner  bool
}

func (u *UI) renderNoticeSettings(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string) {
	s, err := runOp[notify.Setup](u, r, id, "notify_setup", struct{}{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := noticeSettingsView{S: s, Owner: isOwner(id)}
	for _, p := range s.Available {
		v.Phones = append(v.Phones, option{p, phoneName(p)})
	}
	u.renderProblem(w, r, id, status, "notices_settings", i18n.T("Nastavení upozornění"), "notices", problem, v)
}

func (u *UI) noticeSettings(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.renderNoticeSettings(w, r, id, http.StatusOK, "")
}

// noticeStep runs a change of the settings and keeps the person on that page
// when it is refused.
func (u *UI) noticeStep(w http.ResponseWriter, r *http.Request, id *domain.Identity, op string, args any, msg string) {
	if _, err := runOp[any](u, r, id, op, args); err != nil {
		if problem, status, ok := formProblem(err); ok {
			u.renderNoticeSettings(w, r, id, status, problem)
			return
		}
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/notices/settings?msg="+url.QueryEscape(msg))
}

func (u *UI) noticeQuiet(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.noticeStep(w, r, id, "notify_settings", map[string]string{"quiet_from": r.PostFormValue("quiet_from"), "quiet_to": r.PostFormValue("quiet_to")}, "saved")
}

func (u *UI) noticeLate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	n, err := number(r.PostFormValue("minutes"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.noticeStep(w, r, id, "notify_late_set", map[string]int{"minutes": n}, "saved")
}

func (u *UI) deviceAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.noticeStep(w, r, id, "notify_device_add", map[string]string{"service": r.PostFormValue("service"), "name": r.PostFormValue("name"),
		"request_id": r.PostFormValue("request_id")}, "code_sent")
}

// A wrong code is an answer and not an error, so it is read from the result.
func (u *UI) deviceVerify(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	got, err := runOp[notify.Verified](u, r, id, "notify_device_verify", map[string]string{"id": r.PathValue("id"), "code": r.PostFormValue("code")})
	switch {
	case err != nil:
		u.fail(w, r, id, err)
	case !got.Verified:
		u.renderNoticeSettings(w, r, id, http.StatusBadRequest, got.Problem)
	default:
		redirect(w, r, "/notices/settings?msg=phone_ok")
	}
}

func (u *UI) deviceRemove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.noticeStep(w, r, id, "notify_device_remove", map[string]string{"id": r.PathValue("id")}, "phone_removed")
}
