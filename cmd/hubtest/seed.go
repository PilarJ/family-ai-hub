package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"time"
)

var (
	seedWho   = []string{"Děda", "Babička", "Teta Jana", "Strýc Petr", "Soused Novák", "Paní učitelka", "Trenér", "Instalatér", "Doktorka", "Kominík"}
	seedWhat  = []string{"přijede na oběd", "potřebuje pomoc se zahradou", "vrátí půjčený žebřík", "domluvil výlet na Karlštejn", "doporučil opravu střechy", "pošle fotky z dovolené", "chce přesunout schůzku", "přinese švestkový koláč", "potvrdil termín revize kotle", "půjčí přívěsný vozík"}
	seedWhen  = []string{"v pondělí ráno", "v úterý odpoledne", "ve středu večer", "ve čtvrtek po práci", "v pátek před polednem", "v sobotu dopoledne", "v neděli po obědě", "příští týden", "začátkem měsíce", "o prázdninách"}
	seedItems = []string{"mléko a rohlíky", "žárovky do chodby", "granule pro psa", "nové zimní boty", "vstupenky do divadla", "semínka rajčat", "filtr do digestoře", "lepidlo na dlaždice", "dárek k narozeninám", "náhradní klíč od sklepa"}
	seedWords = []string{"výlet", "koláč", "střecha", "žebřík", "dovolená", "kotel", "boty", "divadlo", "rajčata", "klíč", "zahrada", "oběd", "revize", "narozeniny", "pes"}
)

func seedNote(r *rand.Rand, i int) string {
	pick := func(s []string) string { return s[r.IntN(len(s))] }
	if i%3 == 0 {
		return fmt.Sprintf("Nákupní seznam č. %d: %s a %s, koupit %s.", i, pick(seedItems), pick(seedItems), pick(seedWhen))
	}
	return fmt.Sprintf("Poznámka č. %d: %s %s %s. Nezapomenout na %s.", i, pick(seedWho), pick(seedWhat), pick(seedWhen), pick(seedItems))
}

var benchRoles = []string{"bench1", "bench2", "bench3", "bench4"}

type seedOutput struct {
	Drained bool                `json:"queue_drained"`
	Notes   int                 `json:"notes"`
	Tasks   int                 `json:"tasks"`
	Seed    uint64              `json:"seed"`
	IDs     map[string][]string `json:"task_ids"` // readable task IDs per account
}

// notePlan places note i: private spaces of four users, parents, family, home.
func notePlan(i int) (role, space string) {
	role = benchRoles[i%4]
	switch n := (i / 4) % 20; {
	case n < 12:
		return role, "private"
	case n < 14:
		return role, "parents"
	case n < 19:
		return role, "family"
	default:
		return "bench1", "home" // only the home administrator writes there
	}
}

func taskPlan(i int) (role, space string) {
	role = benchRoles[i%4]
	switch (i / 4) % 10 {
	case 8:
		return role, "parents"
	case 9:
		return role, "family"
	}
	return role, "private"
}

// parallel runs fn(0..n-1) with bounded concurrency and stops at the first error.
func parallel(ctx context.Context, n, workers int, fn func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range next {
				if err := fn(ctx, i); err != nil {
					cancel(err)
				}
			}
		})
	}
	for i := 0; i < n && ctx.Err() == nil; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

func cmdSeed(_ *reporter, args []string) error {
	fl := flag.NewFlagSet("seed", flag.ContinueOnError)
	envFile := fl.String("env", "", "environment file")
	out := fl.String("out", "", "kam zapsat ID úkolů")
	notes := fl.Int("notes", 10000, "počet poznámek")
	tasks := fl.Int("tasks", 1000, "počet úkolů")
	seed := fl.Uint64("seed", 1, "semínko generátoru")
	drain := fl.Duration("drain", 30*time.Minute, "čekání na dokončení úkolů")
	if err := fl.Parse(args); err != nil {
		return err
	}
	env, err := loadEnv(*envFile)
	if err != nil {
		return err
	}
	clients := map[string]*api{}
	for _, role := range benchRoles {
		if clients[role], err = env.client(role); err != nil {
			return err
		}
	}
	ctx := context.Background()
	// The text of note i depends only on the seed and i, not on scheduling.
	err = parallel(ctx, *notes, 16, func(ctx context.Context, i int) error {
		role, space := notePlan(i)
		r := rand.New(rand.NewPCG(*seed, uint64(i)))
		_, err := clients[role].call(ctx, "POST", "/v1/memories", map[string]any{"space": space, "text": seedNote(r, i)}, nil, 200, 201)
		return err
	})
	if err != nil {
		return err
	}
	res := seedOutput{Notes: *notes, Tasks: *tasks, Seed: *seed, IDs: map[string][]string{}}
	ids := make([]string, *tasks)
	err = parallel(ctx, *tasks, 8, func(ctx context.Context, i int) error {
		role, space := taskPlan(i)
		r := rand.New(rand.NewPCG(*seed+1, uint64(i)))
		var t struct {
			ID string `json:"id"`
		}
		_, err := clients[role].call(ctx, "POST", "/v1/tasks", map[string]any{"type": "text.summarize", "space": space,
			"instruction": "Shrň: " + seedNote(r, i), "idempotency_key": fmt.Sprintf("seed-%d-%d", *seed, i)}, &t, 200, 201, 202)
		ids[i] = t.ID
		return err
	})
	if err != nil {
		return err
	}
	for i, id := range ids {
		if id == "" {
			return errors.New("a task without an ID")
		}
		role, _ := taskPlan(i)
		res.IDs[role] = append(res.IDs[role], id)
	}
	// The measured runs start from a settled queue.
	// An undrained queue is reported, not hidden: the report says so.
	switch err := waitDrained(ctx, clients, *drain); {
	case errors.Is(err, errNotDrained):
		fmt.Fprintln(os.Stderr, "Varování: "+err.Error())
	case err != nil:
		return err
	default:
		res.Drained = true
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "naplněno: %d poznámek, %d úkolů\n", *notes, *tasks)
	return os.WriteFile(*out, raw, 0o600)
}

var errNotDrained = errors.New("fronta úkolů se nevyprázdnila v časovém limitu")

func waitDrained(ctx context.Context, clients map[string]*api, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		pending := false
		for _, c := range clients {
			for _, state := range []string{"queued", "running", "validating"} {
				var page struct {
					Items []json.RawMessage `json:"items"`
				}
				if _, err := c.call(ctx, "GET", "/v1/tasks?limit=1&state="+state, nil, &page); err != nil {
					return err
				}
				pending = pending || len(page.Items) > 0
			}
		}
		if !pending {
			return nil
		}
		if time.Now().After(deadline) {
			return errNotDrained
		}
		time.Sleep(2 * time.Second)
	}
}
