// Package ical reads and writes iCalendar text (RFC 5545). It keeps every
// property and component, also the ones it does not understand.
package ical

import (
	"errors"
	"slices"
	"strings"
	"unicode/utf8"
)

// Param of a property.
type Param struct {
	Name   string
	Values []string
}

// Prop is one content line. Value is as written, still escaped.
type Prop struct {
	Name   string
	Params []Param
	Value  string
}

// Param returns the first value of a parameter.
func (p Prop) Param(name string) string {
	for _, x := range p.Params {
		if x.Name == name && len(x.Values) > 0 {
			return x.Values[0]
		}
	}
	return ""
}

// Component is a BEGIN..END block.
type Component struct {
	Name     string
	Props    []Prop
	Children []*Component
}

// Get returns the first property of this name.
func (c *Component) Get(name string) (Prop, bool) {
	for _, p := range c.Props {
		if p.Name == name {
			return p, true
		}
	}
	return Prop{}, false
}

// Text is the unescaped value of the first property of this name.
func (c *Component) Text(name string) string {
	p, _ := c.Get(name)
	return Unescape(p.Value)
}

// Add appends a property.
func (c *Component) Add(name, value string, params ...Param) {
	c.Props = append(c.Props, Prop{Name: name, Params: params, Value: value})
}

// Without returns the properties whose names are not listed.
func (c *Component) Without(names ...string) []Prop {
	var out []Prop
	for _, p := range c.Props {
		if !slices.Contains(names, p.Name) {
			out = append(out, p)
		}
	}
	return out
}

const (
	maxLines = 200_000
	maxDepth = 8
)

// ErrSyntax means the text is not iCalendar.
var ErrSyntax = errors.New("ical: not a calendar")

// Parse reads one VCALENDAR.
func Parse(data []byte) (*Component, error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\ufeff")
	// Unfolding: a line that starts with a space or tab continues the last one.
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\n ", ""), "\n\t", "")
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines || !utf8.ValidString(text) {
		return nil, ErrSyntax
	}
	var root *Component
	var stack []*Component
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		p, ok := parseLine(line)
		if !ok {
			return nil, ErrSyntax
		}
		switch p.Name {
		case "BEGIN":
			c := &Component{Name: strings.ToUpper(p.Value)}
			switch {
			case len(stack) >= maxDepth:
				return nil, ErrSyntax
			case len(stack) > 0:
				top := stack[len(stack)-1]
				top.Children = append(top.Children, c)
			case root != nil || c.Name != "VCALENDAR":
				return nil, ErrSyntax
			default:
				root = c
			}
			stack = append(stack, c)
		case "END":
			if len(stack) == 0 || stack[len(stack)-1].Name != strings.ToUpper(p.Value) {
				return nil, ErrSyntax
			}
			stack = stack[:len(stack)-1]
		default:
			if len(stack) == 0 {
				return nil, ErrSyntax
			}
			top := stack[len(stack)-1]
			top.Props = append(top.Props, p)
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, ErrSyntax
	}
	return root, nil
}

// parseLine splits "NAME;P=a,"b:c":value".
func parseLine(line string) (p Prop, ok bool) {
	i := strings.IndexAny(line, ";:")
	if i <= 0 {
		return p, false
	}
	p.Name = strings.ToUpper(line[:i])
	for line[i] == ';' {
		i++
		eq := strings.IndexByte(line[i:], '=')
		if eq < 0 {
			return p, false
		}
		param := Param{Name: strings.ToUpper(line[i : i+eq])}
		i += eq + 1
		for {
			var v string
			if i < len(line) && line[i] == '"' {
				end := strings.IndexByte(line[i+1:], '"')
				if end < 0 {
					return p, false
				}
				v, i = line[i+1:i+1+end], i+end+2
			} else {
				end := strings.IndexAny(line[i:], ",;:")
				if end < 0 {
					return p, false
				}
				v, i = line[i:i+end], i+end
			}
			param.Values = append(param.Values, v)
			if i >= len(line) {
				return p, false
			}
			if line[i] != ',' {
				break
			}
			i++
		}
		p.Params = append(p.Params, param)
	}
	if line[i] != ':' {
		return p, false
	}
	p.Value = line[i+1:]
	return p, true
}

// Encode writes the component with CRLF line ends and folding.
func (c *Component) Encode() []byte {
	var b strings.Builder
	c.write(&b)
	return []byte(b.String())
}

func (c *Component) write(b *strings.Builder) {
	fold(b, "BEGIN:"+c.Name)
	for _, p := range c.Props {
		line := p.Name
		for _, x := range p.Params {
			values := make([]string, len(x.Values))
			for i, v := range x.Values {
				v = strings.Map(func(r rune) rune {
					if r == '"' || r < ' ' {
						return -1
					}
					return r
				}, v)
				if strings.ContainsAny(v, ",;:") {
					v = `"` + v + `"`
				}
				values[i] = v
			}
			line += ";" + x.Name + "=" + strings.Join(values, ",")
		}
		// A raw line break would start a new property.
		fold(b, line+":"+strings.NewReplacer("\r", "", "\n", `\n`).Replace(p.Value))
	}
	for _, child := range c.Children {
		child.write(b)
	}
	fold(b, "END:"+c.Name)
}

// fold breaks a line after at most 75 bytes without splitting a character.
func fold(b *strings.Builder, line string) {
	limit := 75
	for len(line) > limit {
		cut := limit
		for cut > 1 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		b.WriteString(line[:cut])
		b.WriteString("\r\n ")
		line, limit = line[cut:], 74
	}
	b.WriteString(line)
	b.WriteString("\r\n")
}

// Escape writes a TEXT value.
func Escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", "").Replace(s)
}

// Unescape reads a TEXT value.
func Unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == 'n' || s[i] == 'N' {
				b.WriteByte('\n')
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
