package modules

import (
	"reflect"
	"strings"
	"testing"

	"familyhub/internal/ops"
)

// Writing operations whose answer is not a record with its version.
var noRecord = map[string]string{
	"notice_confirm":       "own notifications",
	"notice_act":           "a button of a phone",
	"notify_settings":      "own settings",
	"notify_late_set":      "own settings",
	"notify_device_add":    "own phone",
	"notify_device_verify": "own phone",
	"notify_device_remove": "own phone",
	"doc_number":           "reads one value; it changes only the audit",
	"energy_config_set":    "the one configuration of the Hub, returned with its version",
	"energy_remind":        "returns todo_id, version and visibility of the task",
}

// names are the JSON fields of a struct, also the embedded ones.
func names(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for _, f := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.IsExported() && !f.Anonymous && name != "-" {
			out[name] = true
		}
	}
	return out
}

func isRecord(t reflect.Type) bool {
	n := names(t)
	return n["id"] && n["version"] && n["visibility"]
}

// hasRecord: the answer is a record, or one of its fields is.
func hasRecord(t reflect.Type) bool {
	if t.Kind() != reflect.Struct {
		return false
	}
	if isRecord(t) {
		return true
	}
	for _, f := range reflect.VisibleFields(t) {
		x := f.Type
		for x.Kind() == reflect.Pointer || x.Kind() == reflect.Slice {
			x = x.Elem()
		}
		if f.IsExported() && x.Kind() == reflect.Struct && isRecord(x) {
			return true
		}
	}
	return false
}

// Writing says what was written: its ID, version and who sees it.
func TestWritingAnswersWithIDVersionAndVisibility(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range Catalog.All() {
		if o.Kind == ops.Read {
			continue
		}
		seen[o.Name] = true
		switch has := hasRecord(o.Output); {
		case !has && noRecord[o.Name] == "":
			t.Errorf("%s: %s lacks id, version or visibility", o.Name, o.Output)
		case has && noRecord[o.Name] != "":
			t.Errorf("%s: needs no exception", o.Name)
		}
	}
	for name := range noRecord {
		if !seen[name] {
			t.Errorf("%s: no such writing operation", name)
		}
	}
}
