package gateway

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"familyhub/internal/i18n"
	"familyhub/internal/invisible"
)

var redacted = i18n.T("[skryto]")

// redactor removes the credential of a request from what the server sends back.
// It is a safety net against a server that echoes it by mistake, not a guarantee:
// a hostile server holds the credential anyway and can encode it in any way.
type redactor struct{ forms []string }

// newRedactor takes the credential as sent: a token, or a header value that may
// start with an authentication scheme.
func newRedactor(secret string) *redactor {
	values := []string{secret}
	if _, rest, found := strings.Cut(secret, " "); found {
		values = append(values, strings.TrimSpace(rest))
	}
	r := &redactor{}
	for _, v := range values {
		if len(v) < 6 {
			continue
		}
		escaped := encode(v)
		r.forms = append(r.forms, v, url.QueryEscape(v), url.PathEscape(v))
		if len(escaped) >= 2 {
			r.forms = append(r.forms, string(escaped[1:len(escaped)-1])) // inside JSON text
		}
		for _, e := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			r.forms = append(r.forms, e.EncodeToString([]byte(v)))
		}
	}
	// Longest first, so a padded form is not left with its padding.
	slices.SortFunc(r.forms, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return r
}

func (r *redactor) replace(s string) string {
	for _, f := range r.forms {
		s = strings.ReplaceAll(s, f, redacted)
	}
	return s
}

func bare(s string) string {
	return strings.Map(func(c rune) rune {
		if invisible.Rune(c) {
			return -1
		}
		return c
	}, s)
}

// found reports the credential in a text, also one split by invisible characters.
func (r *redactor) found(s string) bool {
	without := bare(s)
	return slices.ContainsFunc(r.forms, func(f string) bool {
		return strings.Contains(s, f) || strings.Contains(without, bare(f))
	})
}

// apply hides the credential. A text that only contains it once its invisible
// characters are gone loses all of them.
func (r *redactor) apply(s string) string {
	s = r.replace(s)
	if r.found(s) {
		return r.replace(bare(s))
	}
	return s
}

// value applies f to every string and key of decoded JSON.
func walk(v any, f func(string) string) any {
	switch v := v.(type) {
	case string:
		return f(v)
	case []any:
		for i := range v {
			v[i] = walk(v[i], f)
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[f(key)] = walk(item, f)
		}
		return out
	}
	return v
}

// decode reads JSON keeping the numbers as they are written.
func decode(raw []byte) (any, bool) {
	var v any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	return v, d.Decode(&v) == nil
}
