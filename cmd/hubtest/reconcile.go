package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

type reconciliation struct {
	Confirmed   int `json:"confirmed"`
	InDB        int `json:"in_db"`
	Lost        int `json:"lost"`        // confirmed but missing or stored under another key
	Duplicates  int `json:"duplicates"`  // one key stored or returned more than once
	Unconfirmed int `json:"unconfirmed"` // stored although the caller got no ID
}

// reconcile compares "id<TAB>key" lines returned to the client with the rows
// found in the database.
func reconcile(client, db io.Reader) (reconciliation, error) {
	read := func(r io.Reader) ([][2]string, error) {
		var out [][2]string
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			if sc.Text() == "" {
				continue
			}
			id, key, ok := strings.Cut(sc.Text(), "\t")
			if !ok || id == "" || key == "" {
				return nil, errors.New("invalid record line")
			}
			out = append(out, [2]string{id, key})
		}
		return out, sc.Err()
	}
	var res reconciliation
	got, err := read(client)
	if err != nil {
		return res, err
	}
	stored, err := read(db)
	if err != nil {
		return res, err
	}
	res.Confirmed, res.InDB = len(got), len(stored)
	keyOf, ids := map[string]string{}, map[string]int{}
	for _, s := range stored {
		keyOf[s[0]] = s[1]
		ids[s[1]]++
	}
	seenID, seenKey := map[string]bool{}, map[string]bool{}
	for _, g := range got {
		if keyOf[g[0]] != g[1] {
			res.Lost++
		}
		if seenID[g[0]] {
			res.Duplicates++
		}
		seenID[g[0]], seenKey[g[1]] = true, true
	}
	for key, n := range ids {
		res.Duplicates += n - 1
		if !seenKey[key] {
			res.Unconfirmed++
		}
	}
	return res, nil
}

func cmdReconcile(r *reporter, args []string) error {
	fl := flag.NewFlagSet("reconcile", flag.ContinueOnError)
	ids := fl.String("ids", "", "IDs returned to the client")
	dbFile := fl.String("db", "", "rows from the database")
	out := fl.String("out", "", "where to write the result")
	if err := fl.Parse(args); err != nil {
		return err
	}
	a, err := os.Open(*ids)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := os.Open(*dbFile)
	if err != nil {
		return err
	}
	defer b.Close()
	res, err := reconcile(a, b)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(res)
	if *out != "" {
		if err := os.WriteFile(*out, raw, 0o600); err != nil {
			return err
		}
	}
	r.check("A16", "no lost or duplicate tasks", func() (string, error) {
		if res.Confirmed == 0 || res.Lost > 0 || res.Duplicates > 0 {
			return "", fmt.Errorf("%s", raw)
		}
		return string(raw), nil
	})
	return nil
}
