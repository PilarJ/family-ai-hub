package netguard

// JSONLimit counts the values and the nesting of JSON as it streams by, before
// anything is decoded: a short answer made of millions of small values costs
// hundreds of times its size in memory. It also reads server-sent events, whose
// framing has none of the counted characters outside strings.
type JSONLimit struct {
	MaxValues, MaxDepth int

	values, depth  int
	quoted, escape bool
}

// Allow reports whether the text is still within the limits.
func (l *JSONLimit) Allow(p []byte) bool {
	for _, c := range p {
		switch {
		case c == '\n' || c == '\r': // never inside a JSON string
			l.quoted, l.escape = false, false
		case l.escape:
			l.escape = false
		case l.quoted:
			l.escape = c == '\\'
			l.quoted = c != '"'
		case c == '"':
			l.quoted = true
		case c == '{' || c == '[':
			l.depth++
			l.values++
		case c == '}' || c == ']':
			l.depth--
		case c == ',':
			l.values++
		}
	}
	return l.values <= l.MaxValues && l.depth <= l.MaxDepth
}
