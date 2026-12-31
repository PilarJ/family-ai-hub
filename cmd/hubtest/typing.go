package main

// B05: search while typing on a running installation. Every person plants a
// private note with a word of their own and all of them a common one; nothing
// of the others may show up, not even as a number.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type found struct {
	Items []struct {
		Href string `json:"href"`
		Text string `json:"text"`
	} `json:"items"`
	Notice string `json:"notice"`
}

type searcher struct {
	name string
	b    *browser
	rest *api
	word string // only this person knows it
}

// post sends a form of the header search box the way its script does.
func (s searcher) post(ctx context.Context, path string, v url.Values, out any) (int, string, error) {
	u := strings.TrimRight(s.rest.base, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(v.Encode()))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", s.b.base.Scheme+"://"+s.b.base.Host)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	p, err := s.b.send(req)
	if err != nil {
		return 0, "", err
	}
	if out != nil && p.Status == 200 {
		if err := json.Unmarshal([]byte(p.Body), out); err != nil {
			return p.Status, p.Body, fmt.Errorf("%s: the answer is not JSON", path)
		}
	}
	return p.Status, p.Body, nil
}

// search asks both the box and the REST address and requires them to agree.
// It returns the excerpts, the notice and everything that came back.
func (s searcher) search(ctx context.Context, q string) ([]string, string, string, error) {
	var web found
	code, raw, err := s.post(ctx, "/search", url.Values{"q": {q}}, &web)
	if err != nil || code != 200 {
		return nil, "", "", fmt.Errorf("%s: search on the web, status %d", s.name, code)
	}
	var rest struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
	}
	resp, err := s.rest.call(ctx, "GET", "/v1/search?"+url.Values{"q": {q}}.Encode(), nil, &rest)
	if err != nil {
		return nil, "", "", fmt.Errorf("%s: %w", s.name, err)
	}
	if len(rest.Items) != len(web.Items) {
		return nil, "", "", fmt.Errorf("%s: the web returned %d results, REST %d", s.name, len(web.Items), len(rest.Items))
	}
	if len(web.Items) > 0 && web.Notice != fmt.Sprintf("Nalezeno: %d", len(web.Items)) {
		return nil, "", "", fmt.Errorf("%s: the count does not match the shown results", s.name)
	}
	var texts []string
	for _, i := range web.Items {
		texts = append(texts, i.Text)
	}
	return texts, web.Notice, raw + string(resp.Body), nil
}

var reMemory = regexp.MustCompile(`^/memories/([0-9a-f-]{36})$`)

func cmdTyping(r *reporter, args []string) error {
	env, err := commonFlags("typing", args, nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// Made up words, far enough from each other for the typo tolerance.
	const common, accented = "rozcestnikovy", "žížalovník"
	people := []*searcher{{name: "owner", word: "hvozdikovnik"}, {name: "adult", word: "kopretinovnik"}, {name: "child", word: "pampeliskovnik"}}
	for _, p := range people {
		a := env.Accounts[p.name]
		if p.rest, err = env.client(p.name); err != nil {
			return err
		}
		if p.b, err = webSession(ctx, env.BaseURL, a); err != nil {
			return err
		}
	}
	owner := people[0]
	notes := map[string]*searcher{} // ID -> who may delete it
	var taskID string
	keep := func(s *searcher, space, text string) error {
		m, err := saveMemory(ctx, s.rest, map[string]any{"space": space, "text": text})
		if err == nil {
			notes[m.ID] = s
		}
		return err
	}
	if !r.check("B05", "creating private notes of two adults and a child, a family note and a private task", func() (string, error) {
		for _, p := range people {
			if err := keep(p, "private", "Schované: "+p.word+" a "+common); err != nil {
				return "", fmt.Errorf("%s: %w", p.name, err)
			}
		}
		if err := keep(owner, "family", "Pro všechny: "+common+" a "+accented); err != nil {
			return "", err
		}
		t, _, err := createTask(ctx, owner.rest, map[string]any{"type": "text.summarize", "space": "private",
			"instruction": "Shrň " + owner.word + " " + common, "idempotency_key": "b05-" + randomURL(9)})
		taskID = t.ID
		return "", err
	}) {
		return nil
	}
	finds := func(s *searcher, q string, want int, contains string) error {
		texts, _, _, err := s.search(ctx, q)
		if err != nil {
			return err
		}
		if len(texts) != want {
			return fmt.Errorf("%s: %d results instead of %d", s.name, len(texts), want)
		}
		for _, t := range texts {
			if !strings.Contains(t, contains) {
				return fmt.Errorf("%s: a foreign or unrelated result", s.name)
			}
		}
		return nil
	}
	r.check("B05", "search starts from the beginning of a word", func() (string, error) {
		return "", errors.Join(finds(owner, "hvozd", 2, owner.word), finds(people[2], "pampel", 1, people[2].word))
	})
	r.check("B05", "a typo still finds the word", func() (string, error) {
		return "", errors.Join(finds(owner, "hvozdikovnyk", 2, owner.word), finds(people[1], "kopretinovnyk", 1, people[1].word))
	})
	r.check("B05", "diakritika nerozhoduje", func() (string, error) {
		return "", errors.Join(finds(owner, "zizalovnik", 1, accented), finds(owner, "žížalovník", 1, accented), finds(people[2], "zizal", 1, accented))
	})
	r.check("B05", "other people's private notes and tasks do not show, not even in counts", func() (string, error) {
		// Own note and the family one; the owner also has the task.
		for i, want := range []int{3, 2, 2} {
			if err := finds(people[i], common, want, common); err != nil {
				return "", err
			}
		}
		queries := 0
		for _, s := range people {
			_, nothing, _, err := s.search(ctx, "neexistujicnik")
			if err != nil {
				return "", err
			}
			for _, other := range people {
				if other == s {
					continue
				}
				w := other.word
				for _, q := range []string{w, w[:6], w[:len(w)-2] + "yk"} {
					texts, notice, raw, err := s.search(ctx, q)
					if err != nil {
						return "", err
					}
					queries++
					// The query itself is not echoed by either address.
					if len(texts) != 0 || notice != nothing || strings.Contains(raw, w) {
						return "", fmt.Errorf("%s sees a trace of a record of account %s", s.name, other.name)
					}
				}
			}
		}
		if voice, err := env.client("voice"); err == nil {
			resp, err := voice.call(ctx, "GET", "/v1/search?q="+common, nil, nil)
			if err != nil || strings.Contains(string(resp.Body), "Schované") {
				return "", errors.New("the voice account sees a private record")
			}
		}
		return fmt.Sprintf("%d queries for other people's words without a trace", queries), nil
	})
	r.check("B05", "typed text is saved as a private note and only its author sees it", func() (string, error) {
		child := people[2]
		const text = "Koupit sedmikraskovnik"
		var out struct {
			Href string `json:"href"`
		}
		code, _, err := child.post(ctx, "/search/save", url.Values{"text": {text}}, &out)
		m := reMemory.FindStringSubmatch(out.Href)
		if err != nil || code != 200 || m == nil {
			return "", fmt.Errorf("saving: status %d", code)
		}
		privateText(text)
		notes[m[1]] = child
		if err := finds(child, "sedmikrask", 1, text); err != nil {
			return "", err
		}
		for _, s := range people[:2] {
			if err := finds(s, "sedmikrask", 0, text); err != nil {
				return "", err
			}
			if _, err := s.rest.call(ctx, "GET", "/v1/memories/"+m[1], nil, nil, 404); err != nil {
				return "", fmt.Errorf("%s: %w", s.name, err)
			}
		}
		return "", nil
	})
	r.check("B05", "after clean-up the search does not find the test records", func() (string, error) {
		if taskID != "" {
			if _, err := owner.rest.call(ctx, "POST", "/v1/tasks/"+taskID+"/cancel", nil, nil); err != nil {
				return "", err
			}
		}
		for id, s := range notes {
			p, f, err := s.b.openForm(ctx, "/memories/"+id+"/delete", "/delete", nil)
			if err != nil {
				return "", fmt.Errorf("%s: deleting: %w", s.name, err)
			}
			if _, err := s.b.submit(ctx, p, f, first(f.Buttons)); err != nil {
				return "", err
			}
		}
		for _, s := range people {
			texts, _, _, err := s.search(ctx, common)
			if err != nil {
				return "", err
			}
			// A cancelled task stays in the owner's history.
			for _, t := range texts {
				if !strings.HasPrefix(t, "Shrň ") || s != owner {
					return "", fmt.Errorf("%s: the test note remained", s.name)
				}
			}
		}
		return fmt.Sprintf("%d notes deleted, task cancelled", len(notes)), nil
	})
	return nil
}
