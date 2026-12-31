package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Result is one JSON line. Detail never carries secrets or note text: it is
// built from status codes, error codes, counts and IDs only.
type Result struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // pass | fail | skip
	Detail string `json:"detail,omitempty"`
	MS     int64  `json:"ms"`
}

type reporter struct {
	mu     sync.Mutex
	out    io.Writer
	failed int
}

func newReporter() *reporter { return &reporter{out: os.Stdout} }

type skipError struct{ reason string }

func (s skipError) Error() string { return s.reason }

func skipf(format string, args ...any) error { return skipError{fmt.Sprintf(format, args...)} }

// check runs one assertion block and emits its line. A panic counts as fail.
func (r *reporter) check(id, name string, fn func() (string, error)) bool {
	start := time.Now()
	detail, err := func() (detail string, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		return fn()
	}()
	res := Result{ID: id, Name: name, Status: "pass", Detail: detail, MS: time.Since(start).Milliseconds()}
	var sk skipError
	switch {
	case errors.As(err, &sk):
		res.Status, res.Detail = "skip", sk.reason
	case err != nil:
		res.Status, res.Detail = "fail", err.Error()
	}
	r.emit(res)
	return res.Status != "fail"
}

func (r *reporter) emit(res Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if res.Status == "fail" {
		r.failed++
	}
	_ = json.NewEncoder(r.out).Encode(res)
}
