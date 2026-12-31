// Package modules puts the family modules together.
package modules

import (
	"familyhub/internal/agenda"
	"familyhub/internal/album"
	"familyhub/internal/assets"
	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/digest"
	"familyhub/internal/docs"
	"familyhub/internal/energy"
	"familyhub/internal/inventory"
	"familyhub/internal/kids"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/panel"
	"familyhub/internal/pets"
	"familyhub/internal/subs"
	"familyhub/internal/todo"
)

// Catalog has the operations of every module.
var Catalog = ops.NewCatalog(
	core.Ops(),
	agenda.Ops(),
	notify.Ops(),
	todo.Ops(),
	lists.Ops(),
	digest.Ops(),
	meals.Ops(),
	assets.Ops(),
	inventory.Ops(),
	docs.Ops(),
	pets.Ops(),
	kids.Ops(),
	energy.Ops(),
	subs.Ops(),
	album.Ops(),
	calendar.Ops(),
	panel.Ops(),
)
