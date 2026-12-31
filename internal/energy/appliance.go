package energy

import (
	"context"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Kind of the records of appliances.
const Kind = "appliance"

func init() {
	core.Register(core.Kind{Name: Kind, Module: domain.ModEnergy, Label: i18n.T("Spotřebič"), Table: "energy_appliances",
		URL: "/energy/appliances/", Tool: "energy_appliance_list"})
}

// Record is an appliance as it is returned.
type Record struct {
	core.Object
	Phase   string    `json:"phase,omitempty"`
	Profile []Segment `json:"profile"`
	MinRun  int       `json:"min_run_minutes,omitempty"`
	Minutes int       `json:"run_minutes"` // length of one run
}

func (r Record) appliance() Appliance {
	return Appliance{ID: r.ID, Name: r.Title, Phase: r.Phase, Profile: r.Profile, MinRun: r.MinRun}
}

// Records is a list of appliances.
type Records struct {
	Items []Record `json:"items"`
}

func query(ctx context.Context, c *ops.Call, where string, more pgx.NamedArgs) ([]Record, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, a.phase, a.profile, a.min_run `+core.From+
		` JOIN energy_appliances a ON a.object_id=o.id WHERE `+where+` AND `+core.Visible("o")+` ORDER BY o.title, o.id`, core.Args(c, more))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (r Record, err error) {
		err = row.Scan(append(r.Dest(), &r.Phase, &r.Profile, &r.MinRun)...)
		r.Object.Done(c.ID)
		r.Minutes = int(r.appliance().Duration().Minutes())
		return r, err
	})
}

type listIn struct{}

func list(ctx context.Context, c *ops.Call, _ listIn) (Records, error) {
	items, err := query(ctx, c, `o.archived_at IS NULL`, nil)
	return Records{items}, err
}

// Find resolves appliances by their names, in the order asked.
func find(ctx context.Context, c *ops.Call, names []string) ([]Record, error) {
	all, err := list(ctx, c, listIn{})
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, name := range names {
		want := czech.Normalize(strings.TrimSpace(name))
		i := slices.IndexFunc(all.Items, func(r Record) bool { return czech.Normalize(r.Title) == want || r.ID == want })
		if i < 0 {
			var known []string
			for _, r := range all.Items {
				known = append(known, r.Title)
			}
			msg := i18n.T("Spotřebič „") + name + i18n.T("“ neznám.")
			if len(known) > 0 {
				msg += i18n.T(" Možnosti: ") + strings.Join(known, ", ") + "."
			} else {
				msg += i18n.T(" Zatím není založený žádný; přidává je vlastník na stránce Energie.")
			}
			return nil, domain.ErrNotFound.WithMessage(msg)
		}
		out = append(out, all.Items[i])
	}
	return out, nil
}

type saveIn struct {
	Name    string    `json:"name" desc:"Jak spotřebiči doma říkáte: pračka, sušička, bojler." max:"100"`
	Phase   string    `json:"phase,omitempty" desc:"Fáze, na které běží; 3f = třífázový. Bez uvedení se počítá, že může být na kterékoli." enum:"L1,L2,L3,3f"`
	Profile []Segment `json:"profile" desc:"Průběh příkonu po úsecích v pořadí, jak běží." max:"48"`
	MinRun  int       `json:"min_run_minutes,omitempty" desc:"Nejkratší doba chodu; kratší profil pokračuje posledním příkonem." min:"1" max:"1440"`
}

type updateIn struct {
	ID       string    `json:"id" desc:"ID spotřebiče."`
	Version  int       `json:"version,omitempty" desc:"Verze, kterou jste viděli." min:"1"`
	Archived bool      `json:"archived,omitempty" desc:"true = spotřebič už doma není."`
	Name     string    `json:"name" desc:"Název." max:"100"`
	Phase    string    `json:"phase,omitempty" desc:"Fáze, na které běží." enum:"L1,L2,L3,3f"`
	Profile  []Segment `json:"profile" desc:"Celý průběh příkonu po úsecích." max:"48"`
	MinRun   int       `json:"min_run_minutes,omitempty" desc:"Nejkratší doba chodu v minutách." min:"1" max:"1440"`
}

func (in saveIn) check() error {
	total := 0
	for _, s := range in.Profile {
		total += s.Minutes
	}
	if total > 24*60 {
		return domain.ErrInvalid.WithMessage(i18n.T("Jeden běh může trvat nejvýš 24 hodin."))
	}
	return nil
}

func uniqueName(ctx context.Context, c *ops.Call, name, except string) error {
	all, err := list(ctx, c, listIn{})
	if err != nil {
		return err
	}
	for _, r := range all.Items {
		if r.ID != except && czech.Normalize(r.Title) == czech.Normalize(strings.TrimSpace(name)) {
			return domain.ErrStateConflict.WithMessage(i18n.T("Spotřebič s tímto názvem už je."))
		}
	}
	return nil
}

func get(ctx context.Context, c *ops.Call, id string) (Record, error) {
	if !core.ValidID(id) {
		return Record{}, domain.ErrNotFound
	}
	items, err := query(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Record{}, err
	}
	if len(items) == 0 {
		return Record{}, domain.ErrNotFound
	}
	return items[0], nil
}

func create(ctx context.Context, c *ops.Call, in saveIn) (Record, error) {
	if err := owner(c); err != nil {
		return Record{}, err
	}
	if err := in.check(); err != nil {
		return Record{}, err
	}
	if err := uniqueName(ctx, c, in.Name, ""); err != nil {
		return Record{}, err
	}
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: "family", Title: in.Name})
	if err != nil {
		return Record{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO energy_appliances(object_id,phase,profile,min_run) VALUES($1,$2,$3,$4)`,
		o.ID, in.Phase, in.Profile, in.MinRun); err != nil {
		return Record{}, err
	}
	return get(ctx, c, o.ID)
}

func update(ctx context.Context, c *ops.Call, in updateIn) (Record, error) {
	if err := owner(c); err != nil {
		return Record{}, err
	}
	fields := saveIn{Name: in.Name, Phase: in.Phase, Profile: in.Profile, MinRun: in.MinRun}
	if err := fields.check(); err != nil {
		return Record{}, err
	}
	o, err := core.LockWritable(ctx, c, Kind, in.ID, in.Version)
	if err != nil {
		return Record{}, err
	}
	if !in.Archived {
		if err := uniqueName(ctx, c, in.Name, in.ID); err != nil {
			return Record{}, err
		}
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE energy_appliances SET phase=$2, profile=$3, min_run=$4 WHERE object_id=$1`,
		o.ID, in.Phase, in.Profile, in.MinRun); err != nil {
		return Record{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{Title: &in.Name, Archived: &in.Archived}, "updated", nil); err != nil {
		return Record{}, err
	}
	return get(ctx, c, o.ID)
}
