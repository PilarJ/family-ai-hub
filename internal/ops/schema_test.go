package ops

import (
	"encoding/json"
	"reflect"
	"testing"

	"familyhub/internal/domain"
)

type inner struct {
	Every int    `json:"every,omitempty" min:"1" max:"10"`
	Kind  string `json:"kind,omitempty" enum:"a,b"`
	Name  string `json:"name,omitempty"`
}

type outer struct {
	inner
	Name string `json:"name" max:"5"`
}

// What the decoder accepts must be in the schema, and with its limits: clients
// send only what the schema offers.
func TestEmbeddedParameters(t *testing.T) {
	s := schemaOf(reflect.TypeFor[outer]())
	props := s["properties"].(map[string]any)
	if len(props) != 3 || props["every"].(map[string]any)["maximum"] != 10.0 ||
		props["name"].(map[string]any)["maxLength"] != 5 || !reflect.DeepEqual(s["required"], []string{"name"}) {
		t.Fatalf("%v", s)
	}
	for raw, ok := range map[string]bool{
		`{"name":"x","every":10,"kind":"a"}`: true,
		`{"name":"x"}`:                       true,
		`{"name":"x","every":11}`:            false,
		`{"name":"x","every":-1}`:            false,
		`{"name":"x","kind":"c"}`:            false,
		`{"name":"too long"}`:                false,
		`{"every":2}`:                        false,
	} {
		var in outer
		err := decode(json.RawMessage(raw), &in)
		if err == nil {
			err = check(reflect.ValueOf(in), "")
		}
		if (err == nil) != ok || err != nil && domain.AsError(err).Code != domain.ErrInvalid.Code {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
