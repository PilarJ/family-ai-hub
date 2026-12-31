package ops

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const (
	maxKey  = 200
	maxText = 500 // of a string without its own max
	maxList = 200 // items of a list without its own max
)

// Schemer is a parameter type that describes itself.
type Schemer interface{ JSONSchema() map[string]any }

// Checker is a parameter type or a nested object with rules of its own.
type Checker interface{ Check() error }

var (
	schemerType = reflect.TypeFor[Schemer]()
	checkerType = reflect.TypeFor[Checker]()
	timeType    = reflect.TypeFor[time.Time]()
	rawType     = reflect.TypeFor[json.RawMessage]()
)

// field of a parameter struct. Optional ones have omitempty or are pointers.
type field struct {
	index    []int
	name     string
	optional bool
	tag      reflect.StructTag
	typ      reflect.Type
}

// fields are those encoding/json knows, so also the ones of embedded structs;
// of two with the same name the outer one counts.
func fields(t reflect.Type) []field {
	var out []field
	for _, f := range reflect.VisibleFields(t) {
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" || !f.IsExported() {
			continue
		}
		one := field{f.Index, name, strings.Contains(opts, "omitempty") || f.Type.Kind() == reflect.Pointer, f.Tag, f.Type}
		if i := slices.IndexFunc(out, func(o field) bool { return o.name == name }); i < 0 {
			out = append(out, one)
		} else if len(f.Index) < len(out[i].index) {
			out[i] = one
		}
	}
	return out
}

func schemaOf(t reflect.Type) map[string]any {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Implements(schemerType) {
		return reflect.Zero(t).Interface().(Schemer).JSONSchema()
	}
	switch {
	case t == timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	case t == rawType:
		return map[string]any{}
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int64, reflect.Int32:
		return map[string]any{"type": "integer"}
	case reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": schemaOf(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": schemaOf(t.Elem())}
	case reflect.Struct:
		props, required := map[string]any{}, []string{}
		for _, f := range fields(t) {
			props[f.name] = fieldSchema(f)
			if !f.optional {
				required = append(required, f.name)
			}
		}
		s := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	panic("ops: no schema for " + t.String())
}

func fieldSchema(f field) map[string]any {
	s := schemaOf(f.typ)
	if d := f.tag.Get("desc"); d != "" {
		s["description"] = i18n.T(d)
	}
	target := s
	if s["type"] == "array" {
		if n := f.tag.Get("max"); n != "" {
			s["maxItems"] = number(n)
		}
		target = s["items"].(map[string]any)
	}
	if e := f.tag.Get("enum"); e != "" {
		target["enum"] = strings.Split(e, ",")
	}
	if v := f.tag.Get("format"); v != "" {
		target["format"] = v
	}
	switch s["type"] {
	case "string":
		if _, own := s["pattern"]; !own && s["format"] == nil {
			s["maxLength"] = limit(f, maxText)
		}
		if !f.optional {
			s["minLength"] = 1
		}
	case "integer", "number":
		if v := f.tag.Get("min"); v != "" {
			s["minimum"] = number(v)
		}
		if v := f.tag.Get("max"); v != "" {
			s["maximum"] = number(v)
		}
	}
	return s
}

func number(s string) float64 {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		panic("ops: bad number in a tag: " + s)
	}
	return n
}

func limit(f field, otherwise int) int {
	if v := f.tag.Get("max"); v != "" {
		return int(number(v))
	}
	return otherwise
}

// decode refuses unknown parameters: a made-up user_id must fail loudly instead
// of looking as if it had been honoured.
func decode(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		var public *domain.Error
		if asPublic(err, &public) {
			return public
		}
		return domain.ErrInvalid.WithMessage(i18n.T("Neplatné parametry. Použijte jen ty ze schématu; identitu určuje přihlášení, ne parametr."))
	}
	return nil
}

func invalid(name, what string) error {
	return domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T("Pole %s: %s."), name, what))
}

// check enforces the tags on decoded parameters.
func check(v reflect.Value, prefix string) error {
	for _, f := range fields(v.Type()) {
		value, err := v.FieldByIndexErr(f.index)
		if err != nil {
			continue // of an embedded pointer that is nil
		}
		if err := checkValue(value, f, prefix+f.name); err != nil {
			return err
		}
	}
	return nil
}

func checkValue(v reflect.Value, f field, name string) error {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if v.Type().Implements(checkerType) && !v.IsZero() {
		if err := v.Interface().(Checker).Check(); err != nil {
			return err
		}
	}
	switch v.Kind() {
	case reflect.String:
		s := v.String()
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return invalid(name, i18n.T("text obsahuje nepovolené znaky"))
		}
		if n := limit(f, maxText); utf8.RuneCountInString(s) > n {
			return invalid(name, fmt.Sprintf(i18n.T("nejvýš %d znaků"), n))
		}
		if strings.TrimSpace(s) == "" {
			if !f.optional {
				return invalid(name, i18n.T("je povinné"))
			}
			return nil
		}
		if e := f.tag.Get("enum"); e != "" && !slices.Contains(strings.Split(e, ","), s) {
			return invalid(name, i18n.T("povolené hodnoty jsou ")+strings.ReplaceAll(e, ",", ", "))
		}
	case reflect.Int, reflect.Int64, reflect.Int32, reflect.Float64:
		var n float64
		if v.CanInt() {
			n = float64(v.Int())
		} else {
			n = v.Float()
		}
		if n == 0 && f.optional && f.typ.Kind() != reflect.Pointer {
			return nil // left out
		}
		if m := f.tag.Get("min"); m != "" && n < number(m) {
			return invalid(name, i18n.T("nejméně ")+m)
		}
		if m := f.tag.Get("max"); m != "" && n > number(m) {
			return invalid(name, i18n.T("nejvýš ")+m)
		}
	case reflect.Slice:
		if v.Type() == rawType {
			return nil
		}
		if n := limit(f, maxList); v.Len() > n {
			return invalid(name, fmt.Sprintf(i18n.T("nejvýš %d položek"), n))
		}
		if !f.optional && v.Len() == 0 {
			return invalid(name, i18n.T("je povinné"))
		}
		item := field{typ: v.Type().Elem(), tag: reflect.StructTag(`enum:"` + f.tag.Get("enum") + `"`)}
		for i := range v.Len() {
			if err := checkValue(v.Index(i), item, name); err != nil {
				return err
			}
		}
	case reflect.Struct:
		if v.Type() != timeType && !v.Type().Implements(schemerType) {
			return check(v, name+".")
		}
	}
	return nil
}
