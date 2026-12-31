package main

import (
	"context"
	"testing"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/identity"
)

func TestSeedDemoIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := identity.New(dbtest.New(t))
	first, err := seedDemo(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	again, err := seedDemo(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 4 || len(again) != 4 {
		t.Fatal(len(first), len(again))
	}
	for i := range first {
		if first[i].ID != again[i].ID {
			t.Fatal("account recreated:", first[i].Name)
		}
	}
}
