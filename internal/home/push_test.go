package home

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A message without a link carries none: an empty address is not one to open.
func TestPushWithoutLinkHasNoURL(t *testing.T) {
	var got string
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = string(raw)
	}))
	defer ha.Close()
	for _, link := range []string{"", "https://hub.home.arpa/notices"} {
		body := `{"instance":"` + instanceOf(ha.URL, "t") + `","service":"mobile_app_x","title":"a","body":"b","url":"` + link + `"}`
		rec := httptest.NewRecorder()
		push(ha.Client())(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), ha.URL, "t", nil)
		if rec.Code >= 300 || strings.Contains(got, "clickAction") != (link != "") || strings.Contains(got, `"url"`) != (link != "") {
			t.Errorf("link %q: %d, sent %s", link, rec.Code, got)
		}
	}
}
