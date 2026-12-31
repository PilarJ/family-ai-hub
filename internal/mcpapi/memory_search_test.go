package mcpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/memory"
)

// The tool keeps its schema; the beginning of a word and a typo work through it.
func TestMemorySearchPrefixAndTypo(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	id := &domain.Identity{ConnectionKind: domain.ConnSession,
		Principal: domain.Principal{Name: "a", DisplayName: "A", Profile: domain.ProfileAdult}}
	space := domain.Space{Kind: domain.SpacePrivate, Slug: "private:a"}
	if err := pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','a','A')
		RETURNING id`).Scan(&id.Principal.ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('private','private:a','a') RETURNING id`).
		Scan(&space.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'owner')`,
		space.ID, id.Principal.ID); err != nil {
		t.Fatal(err)
	}
	id.Access = []domain.Access{{Space: space, Role: domain.RoleOwner}}
	notes := memory.New(pool)
	if _, err := notes.Save(ctx, id, domain.MemoryInput{Text: "Výlet na Karlštejn."}); err != nil {
		t.Fatal(err)
	}
	a := &api{cfg: Config{Memories: notes}}
	for _, query := range []string{"karlš", "karlstein"} {
		args, _ := json.Marshal(map[string]any{"query": query})
		text, _, err := a.memorySearch(ctx, id, args)
		if err != nil || !strings.Contains(text, "Karlštejn") {
			t.Errorf("%q: %q %v", query, text, err)
		}
	}
}
