package inventory_test

import (
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
)

// The stored answer names every place above the thing, so all have to be
// visible when it is repeated.
func TestReplayAfterAPlaceWasHidden(t *testing.T) {
	w := famtest.New(t, catalog)
	house := add(w, "adam", "Chata", "house", "", args{"space": "family"})
	room := add(w, "adam", "Sklep", "room", house, args{"space": "family"})
	thing := add(w, "adam", "Vrtačka", "thing", house, args{"space": "family"})
	w.Publish("hlas", domain.ModInventory)
	in := args{"item": thing, "to": room, "request_id": "m"}
	famtest.Do[any](w, "hlas", "inventory_move", in)
	famtest.Do[any](w, "hlas", "inventory_move", in)
	_, err := w.Pool.Exec(ctx, `UPDATE objects SET quiet=true WHERE id=$1`, house)
	w.Must(err)
	w.Refused("hlas", "inventory_move", in, domain.ErrNotFound)
}
