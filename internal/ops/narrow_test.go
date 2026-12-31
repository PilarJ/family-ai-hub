package ops_test

import (
	"slices"
	"testing"

	"familyhub/internal/modules"
	"familyhub/internal/ops"
)

// An operation that takes a space either moves the record there, and is marked
// so, or only chooses whose records it works with. A new one has to say which.
func TestEverySpaceParameterIsDecided(t *testing.T) {
	chooses := []string{"meal_plan_set", "meal_shopping_export", "meal_stock_set", "meal_restriction_set"}
	for _, o := range modules.Catalog.All() {
		properties := o.Input["properties"].(map[string]any)
		if _, has := properties["space"]; has && o.Kind == ops.Change && !o.Moves && !slices.Contains(chooses, o.Name) {
			t.Errorf("%s: does its space move a record?", o.Name)
		}
		for _, name := range []string{"calendar", "container"} {
			if _, has := properties[name]; has && o.Kind == ops.Change {
				t.Errorf("%s: moving by %s is not known to narrow", o.Name, name)
			}
		}
	}
}
