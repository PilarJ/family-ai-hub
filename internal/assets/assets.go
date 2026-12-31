// Package assets is the garage and service book of the household: cars, bikes,
// boilers and appliances, what was done to them, what is planned and what
// expires. Thresholds and dates come only from people; nothing is estimated.
package assets

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

const (
	Kind     = "asset"
	KindLog  = "service_log"
	KindPlan = "maintenance_plan"
)

func init() {
	core.Register(
		core.Kind{Name: Kind, Module: domain.ModAssets, Label: i18n.T("Majetek"), Table: "assets", URL: "/assets/", Tool: "asset_get"},
		core.Kind{Name: KindLog, Module: domain.ModAssets, Label: i18n.T("Servisní záznam"), Table: "service_logs", URL: "/service/", Tool: "service_log_list",
			Refs: []string{"plan_before.base_log"}},
		core.Kind{Name: KindPlan, Module: domain.ModAssets, Label: i18n.T("Plán údržby"), Table: "maintenance_plans", URL: "/plans/", Tool: "maintenance_plan_list",
			Refs: []string{"state.base_log"}},
	)
}

const types = "car,bike,boiler,aircon,water_heater,pv,appliance,other"

// TypeNames are the types as people say them.
var TypeNames = map[string]string{"car": i18n.T("auto"), "bike": i18n.T("kolo"), "boiler": i18n.T("kotel"), "aircon": i18n.T("klimatizace"),
	"water_heater": i18n.T("bojler"), "pv": i18n.T("fotovoltaika"), "appliance": i18n.T("spotřebič"), "other": i18n.T("jiné")}

// typeWords turn a word of a sentence into a type: „auto“ means any car.
var typeWords = func() map[string]string {
	m := map[string]string{}
	for typ, words := range map[string]string{
		"car": "auto auta autě vůz vozu voze vozidlo car cars vehicle", "bike": "kolo kola bicykl bike bikes bicycle", "boiler": "kotel kotle kotli boiler",
		"aircon": "klimatizace klima klimatizaci klimu aircon", "water_heater": "bojler bojleru bojleri heater",
		"pv": "fotovoltaika fotovoltaiku fve elektrárna elektrárny elektrárnu solar pv", "appliance": "spotřebič spotřebiče spotřebiči appliance appliances",
	} {
		for _, t := range czech.Tokens(words) {
			m[t] = typ
		}
	}
	return m
}()

// Asset is a thing the household takes care of. Plate and VIN are never given
// to a shared panel or microphone.
type Asset struct {
	core.Object
	Type       string   `json:"type"`
	Aliases    []string `json:"aliases,omitempty"`
	Plate      string   `json:"plate,omitempty"`
	VIN        string   `json:"vin,omitempty"`
	Make       string   `json:"make,omitempty"`
	Model      string   `json:"model,omitempty"`
	Year       int      `json:"year,omitempty"`
	Note       string   `json:"note,omitempty"`
	KmAlias    string   `json:"odometer_alias,omitempty"`
	HoursAlias string   `json:"hours_alias,omitempty"`
}

func (a Asset) Text() string {
	return fmt.Sprintf(i18n.T("%s (%s). Vidí: %s."), a.Title, TypeNames[a.Type], a.Visibility)
}

func (a Asset) body() string {
	// Plate and VIN are left out on purpose: search answers devices too.
	return strings.Join(append(slices.Clone(a.Aliases), a.Make, a.Model, a.Note), "\n")
}

const assetColumns = core.Columns + `, a.type, a.aliases, a.plate, a.vin, a.make, a.model, coalesce(a.year,0), a.note, a.km_alias, a.hours_alias`

func query(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Asset, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+assetColumns+core.From+` JOIN assets a ON a.object_id=o.id WHERE `+core.Visible("o")+
		` AND (`+where+`) ORDER BY o.title, o.created_at`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (a Asset, err error) {
		err = r.Scan(append(a.Dest(), &a.Type, &a.Aliases, &a.Plate, &a.VIN, &a.Make, &a.Model, &a.Year, &a.Note, &a.KmAlias, &a.HoursAlias)...)
		a.Object.Done(c.ID)
		if c.ID != nil && c.ID.Principal.SharedDevice() {
			a.Plate, a.VIN = "", ""
		}
		return a, err
	})
}

// Get reads one asset the caller can see.
func Get(ctx context.Context, c *ops.Call, id string) (Asset, error) {
	if !core.ValidID(id) {
		return Asset{}, domain.ErrNotFound
	}
	list, err := query(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Asset{}, err
	}
	if len(list) == 0 {
		return Asset{}, domain.ErrNotFound
	}
	return list[0], nil
}

// Question is asked instead of guessing which asset was meant.
type Question struct {
	Question string   `json:"question"`
	Choices  []Choice `json:"choices"`
}

type Choice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// Ask is embedded in answers that may be a question. Then nothing was written.
type Ask struct {
	Status   string    `json:"status"` // ok, question
	Question *Question `json:"question,omitempty"`
}

func (a Ask) text() string {
	if a.Question == nil {
		return ""
	}
	return a.Question.Question + i18n.T(" (Nic jsem nezapsal.)")
}

func asking(q *Question) Ask { return Ask{Status: "question", Question: q} }

var answered = Ask{Status: "ok"}

func ask(list []Asset, ref string) *Question {
	q := &Question{Choices: []Choice{}}
	cars := len(list) > 0
	names := make([]string, len(list))
	for i, a := range list {
		q.Choices = append(q.Choices, Choice{ID: a.ID, Name: a.Title, Type: a.Type})
		names[i], cars = a.Title, cars && a.Type == "car"
	}
	which := i18n.T("Kterou věc")
	if cars {
		which = i18n.T("Které auto")
	}
	q.Question = which + i18n.T(" myslíte: ") + strings.Join(names, ", ") + "?"
	if ref != "" {
		q.Question = i18n.T("„") + ref + i18n.T("“ neurčuje jednu věc. ") + q.Question
	}
	return q
}

// Resolve finds the one asset a person meant by an ID, a name, an alias or a
// word such as „auto“, in any case form. With no single one it asks.
func Resolve(ctx context.Context, c *ops.Call, ref string) (Asset, *Question, error) {
	ref = strings.TrimSpace(ref)
	if core.ValidID(ref) {
		a, err := Get(ctx, c, ref)
		return a, nil, err
	}
	all, err := query(ctx, c, `o.archived_at IS NULL`, nil)
	if err != nil {
		return Asset{}, nil, err
	}
	if len(all) == 0 {
		return Asset{}, nil, domain.ErrNotFound.WithMessage(i18n.T("Zatím tu není žádné auto ani zařízení. Založte ho nejdřív (asset_create)."))
	}
	found := match(all, ref)
	switch {
	case len(found) == 1:
		return found[0], nil, nil
	case len(found) == 0:
		return Asset{}, ask(all, ref), nil
	}
	return Asset{}, ask(found, ref), nil
}

func match(all []Asset, ref string) []Asset {
	want := czech.Vector(ref)
	if len(want) == 0 {
		return all
	}
	// A name or alias said whole wins over anything looser.
	exact := filter(all, func(a Asset) bool {
		return slices.ContainsFunc(append([]string{a.Title}, a.Aliases...), func(n string) bool { return slices.Equal(czech.Vector(n), want) })
	})
	if len(exact) > 0 {
		return exact
	}
	var typ string
	rest := slices.DeleteFunc(slices.Clone(want), func(t string) bool {
		if v, ok := typeWords[t]; ok {
			typ = v
			return true
		}
		return false
	})
	return filter(all, func(a Asset) bool {
		if typ != "" && a.Type != typ {
			return false
		}
		have := czech.Vector(strings.Join(append([]string{a.Title, a.Make, a.Model}, a.Aliases...), " "))
		return !slices.ContainsFunc(rest, func(t string) bool { return !slices.Contains(have, t) })
	})
}

func filter[T any](list []T, keep func(T) bool) []T {
	var out []T
	for _, v := range list {
		if keep(v) {
			out = append(out, v)
		}
	}
	return out
}

// CreateIn are the parameters of a new asset.
type CreateIn struct {
	Type          string   `json:"type" desc:"Druh: car, bike, boiler, aircon, water_heater, pv, appliance, other." enum:"car,bike,boiler,aircon,water_heater,pv,appliance,other"`
	Name          string   `json:"name" desc:"Název, podle kterého se pozná, například Modrá Octavia." max:"200"`
	Aliases       []string `json:"aliases,omitempty" desc:"Jak se mu doma říká (modré auto, rodinné auto). U dvou aut stejné značky ať se liší." max:"20"`
	Space         string   `json:"space,omitempty" desc:"Kdo ho uvidí: slug z whoami. Bez něj je soukromý; auto rodiny patří do family."`
	Plate         string   `json:"plate,omitempty" desc:"SPZ, nepovinná. Na panel ani hlasu se neposílá." max:"20"`
	VIN           string   `json:"vin,omitempty" desc:"VIN, nepovinný. Na panel ani hlasu se neposílá." max:"40"`
	Make          string   `json:"make,omitempty" desc:"Značka." max:"100"`
	Model         string   `json:"model,omitempty" desc:"Model." max:"100"`
	Year          int      `json:"year,omitempty" desc:"Rok výroby." min:"1900" max:"2100"`
	Note          string   `json:"note,omitempty" desc:"Poznámka." max:"4000"`
	OdometerAlias string   `json:"odometer_alias,omitempty" desc:"Schválený alias senzoru Home Assistantu se stavem km." max:"100"`
	HoursAlias    string   `json:"hours_alias,omitempty" desc:"Schválený alias senzoru Home Assistantu s motohodinami." max:"100"`
	Quiet         bool     `json:"quiet,omitempty" desc:"Citlivé: nikdy na sdíleném panelu ani hlasem."`
}

// checkAlias lets through only a sensor the caller is allowed to read.
func checkAlias(ctx context.Context, c *ops.Call, alias string) error {
	if alias == "" {
		return nil
	}
	if c.Env.Home != nil {
		list, err := c.Env.Home.Aliases(ctx, c.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(list, func(s domain.HomeState) bool { return s.Alias == alias }) {
			return nil
		}
	}
	return domain.ErrInvalid.WithMessage(i18n.T("Tento senzor Home Assistantu nemáte schválený. Schvaluje se v nastavení domácnosti."))
}

func clean(list []string) []string {
	out := []string{}
	for _, s := range list {
		if s = strings.Join(strings.Fields(s), " "); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// Create adds an asset.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Asset, error) {
	a := Asset{Type: in.Type, Aliases: clean(in.Aliases), Plate: in.Plate, VIN: in.VIN, Make: in.Make, Model: in.Model,
		Year: in.Year, Note: in.Note, KmAlias: in.OdometerAlias, HoursAlias: in.HoursAlias}
	for _, alias := range []string{a.KmAlias, a.HoursAlias} {
		if err := checkAlias(ctx, c, alias); err != nil {
			return a, err
		}
	}
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: in.Space, Title: in.Name, Body: a.body(), Quiet: in.Quiet})
	if err != nil {
		return a, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO assets(object_id,type,aliases,plate,vin,make,model,year,note,km_alias,hours_alias)
		VALUES($1,$2,$3,$4,$5,$6,$7,nullif($8,0),$9,$10,$11)`,
		o.ID, a.Type, a.Aliases, a.Plate, a.VIN, a.Make, a.Model, a.Year, a.Note, a.KmAlias, a.HoursAlias); err != nil {
		return a, err
	}
	return Get(ctx, c, o.ID)
}

// UpdateIn changes an asset; only what is given.
type UpdateIn struct {
	ID            string    `json:"id" desc:"ID majetku."`
	Version       int       `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Type          *string   `json:"type,omitempty" desc:"Druh." enum:"car,bike,boiler,aircon,water_heater,pv,appliance,other"`
	Name          *string   `json:"name,omitempty" desc:"Nový název." max:"200"`
	Aliases       *[]string `json:"aliases,omitempty" desc:"Všechny přezdívky (nahradí staré)." max:"20"`
	Plate         *string   `json:"plate,omitempty" desc:"SPZ." max:"20"`
	VIN           *string   `json:"vin,omitempty" desc:"VIN." max:"40"`
	Make          *string   `json:"make,omitempty" desc:"Značka." max:"100"`
	Model         *string   `json:"model,omitempty" desc:"Model." max:"100"`
	Year          *int      `json:"year,omitempty" desc:"Rok výroby." min:"1900" max:"2100"`
	Note          *string   `json:"note,omitempty" desc:"Poznámka." max:"4000"`
	OdometerAlias *string   `json:"odometer_alias,omitempty" desc:"Alias senzoru km, prázdný ho odpojí." max:"100"`
	HoursAlias    *string   `json:"hours_alias,omitempty" desc:"Alias senzoru motohodin, prázdný ho odpojí." max:"100"`
	Quiet         *bool     `json:"quiet,omitempty" desc:"Nikdy na panelu ani hlasem."`
	Archived      *bool     `json:"archived,omitempty" desc:"Vyřadit (prodané, zrušené) nebo vrátit."`
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// Update changes an asset.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Asset, error) {
	if (in.Name != nil || in.Quiet != nil) && core.ValidID(in.ID) {
		if err := holdTasks(ctx, c, "asset_id", in.ID); err != nil {
			return Asset{}, err
		}
	}
	o, err := core.LockWritable(ctx, c, Kind, in.ID, in.Version)
	if err != nil {
		return Asset{}, err
	}
	a, err := Get(ctx, c, o.ID)
	if err != nil {
		return a, err
	}
	// Only a new binding is checked: who does not have the sensor bound now can
	// still change the rest.
	for _, x := range []struct {
		alias *string
		bound string
	}{{in.OdometerAlias, a.KmAlias}, {in.HoursAlias, a.HoursAlias}} {
		if x.alias != nil && *x.alias != x.bound {
			if err := checkAlias(ctx, c, *x.alias); err != nil {
				return a, err
			}
		}
	}
	set(&a.Type, in.Type)
	if in.Aliases != nil {
		a.Aliases = clean(*in.Aliases)
	}
	set(&a.Plate, in.Plate)
	set(&a.VIN, in.VIN)
	set(&a.Make, in.Make)
	set(&a.Model, in.Model)
	set(&a.Year, in.Year)
	set(&a.Note, in.Note)
	set(&a.KmAlias, in.OdometerAlias)
	set(&a.HoursAlias, in.HoursAlias)
	if _, err := c.Tx.Exec(ctx, `UPDATE assets SET type=$2, aliases=$3, plate=$4, vin=$5, make=$6, model=$7, year=nullif($8,0), note=$9,
		km_alias=$10, hours_alias=$11 WHERE object_id=$1`,
		a.ID, a.Type, a.Aliases, a.Plate, a.VIN, a.Make, a.Model, a.Year, a.Note, a.KmAlias, a.HoursAlias); err != nil {
		return a, err
	}
	body := a.body()
	was := o
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Name, Quiet: in.Quiet, Archived: in.Archived, Body: &body}, "updated", nil); err != nil {
		return a, err
	}
	if err := followAsset(ctx, c, was, o); err != nil {
		return a, err
	}
	return Get(ctx, c, a.ID)
}

// ListIn narrows the list.
type ListIn struct {
	Type     string `json:"type,omitempty" desc:"Jen tento druh." enum:"car,bike,boiler,aircon,water_heater,pv,appliance,other"`
	Query    string `json:"query,omitempty" desc:"Název nebo přezdívka, v libovolném pádu." max:"200"`
	Archived bool   `json:"archived,omitempty" desc:"Zahrnout vyřazené."`
}

// List of assets.
type List struct {
	Items []Asset `json:"items"`
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádný majetek.")
	}
	var b strings.Builder
	for _, a := range l.Items {
		b.WriteString(a.Text() + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Find lists assets.
func Find(ctx context.Context, c *ops.Call, in ListIn) (List, error) {
	items, err := query(ctx, c, `(@type='' OR a.type=@type) AND (@archived OR o.archived_at IS NULL)`,
		pgx.NamedArgs{"type": in.Type, "archived": in.Archived})
	if err != nil {
		return List{}, err
	}
	if strings.TrimSpace(in.Query) != "" {
		items = match(items, in.Query)
	}
	if items == nil {
		items = []Asset{}
	}
	return List{items}, nil
}
