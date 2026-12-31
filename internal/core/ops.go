package core

import (
	"context"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

type findIn struct {
	Query string `json:"query" desc:"Hledaná slova česky; stačí začátek slova." max:"200"`
	Space string `json:"space,omitempty" desc:"Omezit na prostor (slug z whoami)."`
	Limit int    `json:"limit,omitempty" desc:"Nejvyšší počet výsledků, výchozí 8." min:"1" max:"20"`
}

type findOut struct {
	Items []domain.SearchHit `json:"items"`
}

type idIn struct {
	ID string `json:"id" desc:"ID záznamu."`
}

type historyOut struct {
	Items []HistoryItem `json:"items"`
}

type filesOut struct {
	Items []File `json:"items"`
}

// Ops are the operations over any record.
func Ops() []ops.Op {
	return []ops.Op{
		ops.Define(ops.Meta{Name: "record_find", Title: i18n.T("Hledat záznamy"), Route: "GET /v1/records", Kind: ops.Read, Profiles: ops.AllUse,
			Description: i18n.T("Najde záznamy modulů (úkoly pro lidi, události, seznamy, auta, doklady, věci…) podle názvu a popisu. Použij, když neznáš ID nebo nevíš, ve kterém modulu věc je. Poznámky hledej přes memory_search, práci agentů přes task_list. Pole kind říká druh záznamu, detail načti nástrojem daného modulu.")},
			func(ctx context.Context, c *ops.Call, in findIn) (findOut, error) {
				q, err := domain.SearchQuery{Text: in.Query, Limit: in.Limit, Space: in.Space}.Check()
				if err != nil {
					return findOut{}, err
				}
				hits, err := find(ctx, c, q)
				if hits == nil {
					hits = []domain.SearchHit{}
				}
				return findOut{hits}, err
			}),
		ops.Define(ops.Meta{Name: "record_history", Title: i18n.T("Historie záznamu"), Route: "GET /v1/records/{id}/history", Kind: ops.Read, Profiles: ops.People,
			Description: i18n.T("Vrátí, kdo a kdy záznam změnil. Použij na dotaz „kdo to změnil“ nebo „kdy se to stalo“.")},
			func(ctx context.Context, c *ops.Call, in idIn) (historyOut, error) {
				if _, err := readable(ctx, c, in.ID); err != nil {
					return historyOut{}, err
				}
				items, err := History(ctx, c, in.ID, 100)
				return historyOut{items}, err
			}),
		ops.Define(ops.Meta{Name: "record_files", Title: i18n.T("Soubory záznamu"), Route: "GET /v1/records/{id}/files", Kind: ops.Read, Profiles: ops.People,
			Description: i18n.T("Vypíše soubory přiložené k záznamu (účtenky, fotografie, skeny). Obsah souboru se otevírá ve webové správě Hubu.")},
			func(ctx context.Context, c *ops.Call, in idIn) (filesOut, error) {
				if _, err := readable(ctx, c, in.ID); err != nil {
					return filesOut{}, err
				}
				items, err := Files(ctx, c, in.ID)
				return filesOut{items}, err
			}),
	}
}

// readable loads a record of a module that is on and that the caller may read.
func readable(ctx context.Context, c *ops.Call, objectID string) (Object, error) {
	o, err := Load(ctx, c, "", objectID)
	if err == nil && !c.May(ctx, kinds[o.Kind].Tool) {
		err = domain.ErrNotFound
	}
	return o, err
}

// Publish lets a shared device show a module of the family space, or one record
// of it. Only a parent decides that.
func Publish(ctx context.Context, c *ops.Call, deviceID, module, objectID string) error {
	var profile domain.Profile
	if err := c.Tx.QueryRow(ctx, `SELECT profile FROM principals WHERE id=$1 AND status='active'`, deviceID).Scan(&profile); err != nil {
		return domain.ErrNotFound
	}
	if !(domain.Principal{Profile: profile}).SharedDevice() || !domain.KnownModule(module) {
		return domain.ErrInvalid
	}
	if err := mayPublish(c); err != nil {
		return err
	}
	var object *string
	if objectID != "" {
		o, err := Load(ctx, c, "", objectID)
		if err != nil {
			return err
		}
		if o.SpaceKind != domain.SpaceFamily || o.Module != module {
			return domain.ErrInvalid.WithMessage(i18n.T("Zveřejnit jde jen záznam z rodinného prostoru."))
		}
		object = &objectID
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO publications(principal_id,module,object_id,created_by,created_at) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT DO NOTHING`, deviceID, module, object, c.ID.Principal.ID, c.Now); err != nil {
		return err
	}
	c.Touch("principal", deviceID, "")
	return nil
}

func Unpublish(ctx context.Context, c *ops.Call, deviceID, module, objectID string) error {
	if err := mayPublish(c); err != nil {
		return err
	}
	_, err := c.Tx.Exec(ctx, `DELETE FROM publications WHERE principal_id=$1 AND module=$2 AND coalesce(object_id::text,'')=$3`, deviceID, module, objectID)
	c.Touch("principal", deviceID, "")
	return err
}

// PublishedModules lists the modules a shared device shows as a whole.
func PublishedModules(ctx context.Context, c *ops.Call, deviceID string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT module FROM publications WHERE principal_id=$1 AND object_id IS NULL ORDER BY module`, deviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func mayPublish(c *ops.Call) error {
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpaceFamily && a.Role == domain.RoleParent {
			return nil
		}
	}
	return domain.ErrForbidden
}
