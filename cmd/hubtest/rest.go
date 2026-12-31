package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var httpClient = &http.Client{
	Timeout:   20 * time.Second,
	Transport: &http.Transport{MaxIdleConns: 64, MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute},
}

// api is a REST client for one bearer credential.
type api struct {
	base  string
	token string
	hc    *http.Client
	// engine is sent with every claim of a node; it must match its registration.
	engine string
}

type response struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r response) errorCode() string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &e)
	return e.Error.Code
}

func (c *api) do(ctx context.Context, method, path string, body any) (response, error) {
	var rd io.Reader
	if body != nil {
		registerPrivate(body)
		raw, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.base, "/")+path, rd)
	if err != nil {
		return response{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	hc := c.hc
	if hc == nil {
		hc = httpClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return response{}, fmt.Errorf("%s %s: connection failed", method, pathOnly(path))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return response{}, fmt.Errorf("%s %s: reading the response failed", method, pathOnly(path))
	}
	return response{resp.StatusCode, resp.Header, raw}, nil
}

// pathOnly drops the query: search terms must not end up in results.
func pathOnly(p string) string {
	p, _, _ = strings.Cut(p, "?")
	return p
}

// call expects one of the wanted statuses and decodes the body into out.
func (c *api) call(ctx context.Context, method, path string, body, out any, want ...int) (response, error) {
	r, err := c.do(ctx, method, path, body)
	if err != nil {
		return r, err
	}
	if len(want) == 0 {
		want = []int{200}
	}
	for _, w := range want {
		if r.Status == w {
			if out != nil && len(r.Body) > 0 {
				if err := json.Unmarshal(r.Body, out); err != nil {
					return r, fmt.Errorf("%s %s: the response is not the expected JSON", method, pathOnly(path))
				}
			}
			return r, nil
		}
	}
	return r, fmt.Errorf("%s %s: status %d %s, expected %v", method, pathOnly(path), r.Status, r.errorCode(), want)
}
