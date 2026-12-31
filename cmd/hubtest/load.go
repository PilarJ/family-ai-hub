package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	opGet    = "task_get"
	opSearch = "memory_search"
	opCreate = "task_create"
	// Search while typing runs beside the mix of A16 and is judged on its own.
	opTyping = "quick_search"
)

// opFor returns the operation of request i. Every block of ten requests holds
// exactly five reads, three searches and two inserts in a seeded order.
func opFor(seed uint64, i int) string {
	block := [10]string{opGet, opGet, opGet, opGet, opGet, opSearch, opSearch, opSearch, opCreate, opCreate}
	r := rand.New(rand.NewPCG(seed, uint64(i/10)))
	r.Shuffle(len(block), func(a, b int) { block[a], block[b] = block[b], block[a] })
	return block[i%10]
}

type sample struct {
	op      string
	ms      float64
	err     string // empty on success
	timeout bool
}

// openLoop fires n requests at a constant arrival rate. Latency counts from
// the intended send time, so a stalled server or client cannot hide delay.
func openLoop(n int, rate float64, do func(i int) sample) ([]sample, time.Duration) {
	out := make([]sample, n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range n {
		intended := start.Add(time.Duration(float64(i) / rate * float64(time.Second)))
		time.Sleep(time.Until(intended))
		wg.Go(func() {
			s := do(i)
			s.ms = float64(time.Since(intended).Microseconds()) / 1000
			out[i] = s
		})
	}
	wg.Wait()
	return out, time.Since(start)
}

type opReport struct {
	latency
	Errors   int            `json:"errors"`
	Timeouts int            `json:"timeouts"`
	Codes    map[string]int `json:"error_codes,omitempty"`
}

type loadReport struct {
	Rate     float64 `json:"target_rps"`
	Duration float64 `json:"duration_s"`
	Planned  float64 `json:"planned_duration_s"`
	Warmup   float64 `json:"warmup_s"`
	// Inserts of the warm up, which also belong into the reconciliation.
	WarmupCreated       int                 `json:"warmup_created"`
	WarmupFailedCreates int                 `json:"warmup_failed_creates"`
	Sent                int                 `json:"sent"`
	Succeeded           int                 `json:"succeeded"`
	Throughput          float64             `json:"throughput_rps"`
	Ops                 map[string]opReport `json:"ops"`
	// What the generator itself used while measuring; missing = not measured.
	GeneratorCPU *generatorCPU `json:"generator_cpu,omitempty"`
	// Not part of Sent, Ops or the targets of A16.
	Typing *opReport `json:"typing,omitempty"`
}

type generatorCPU struct {
	Seconds    float64 `json:"cpu_seconds"`     // user and system
	AvgPercent float64 `json:"avg_cpu_percent"` // 100 = one CPU
}

// processCPU is the CPU time this process has used so far.
func processCPU() (time.Duration, error) {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		return 0, fmt.Errorf("getrusage: %w", err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano()), nil
}

// addWarmup keeps what the warm up says about the measured run.
func (rep *loadReport) addWarmup(warm loadReport) {
	rep.Warmup = warm.Duration
	rep.WarmupCreated, rep.WarmupFailedCreates = warm.creates()
}

// creates counts the task_create requests that returned an ID and those that did not.
func (rep loadReport) creates() (ok, failed int) {
	o := rep.Ops[opCreate]
	return o.N - o.Errors - o.Timeouts, o.Errors + o.Timeouts
}

func aggregate(samples []sample, rate float64, elapsed time.Duration) loadReport {
	rep := loadReport{Rate: rate, Duration: elapsed.Seconds(), Sent: len(samples), Ops: map[string]opReport{}}
	ms := map[string][]float64{}
	for _, s := range samples {
		o := rep.Ops[s.op]
		switch {
		case s.timeout:
			o.Timeouts++
		case s.err != "":
			o.Errors++
			if o.Codes == nil {
				o.Codes = map[string]int{}
			}
			o.Codes[s.err]++
		default:
			rep.Succeeded++
		}
		rep.Ops[s.op] = o
		// Failed and timed out requests keep their latency in the percentiles.
		ms[s.op] = append(ms[s.op], s.ms)
	}
	for op, o := range rep.Ops {
		o.latency = summarize(ms[op])
		rep.Ops[op] = o
	}
	if elapsed > 0 {
		rep.Throughput = float64(rep.Succeeded) / elapsed.Seconds()
	}
	return rep
}

func cmdLoad(_ *reporter, args []string) error {
	fl := flag.NewFlagSet("load", flag.ContinueOnError)
	envFile := fl.String("env", "", "environment file")
	base := fl.String("base", "", "API address other than in the environment file")
	seedFile := fl.String("seed-file", "", "output of the seed command")
	rate := fl.Float64("rate", 20, "total requests per second")
	warmup := fl.Duration("warmup", time.Minute, "warm-up")
	duration := fl.Duration("duration", 5*time.Minute, "run length")
	run := fl.String("run", "1", "run label (part of the keys)")
	idsFile := fl.String("ids", "", "where to write the returned IDs")
	outFile := fl.String("out", "", "where to write the result")
	mixSeed := fl.Uint64("mix-seed", 42, "seed of the operation order")
	typingRate := fl.Float64("typing-rate", 0, "extra search while typing, queries per second")
	if err := fl.Parse(args); err != nil {
		return err
	}
	env, err := loadEnv(*envFile)
	if err != nil {
		return err
	}
	if *base != "" {
		env.BaseURL = *base
	}
	raw, err := os.ReadFile(*seedFile)
	if err != nil {
		return err
	}
	var seeded seedOutput
	if err := json.Unmarshal(raw, &seeded); err != nil {
		return err
	}
	clients := make([]*api, len(benchRoles))
	hc := *httpClient
	hc.Timeout = 10 * time.Second
	for i, role := range benchRoles {
		if clients[i], err = env.client(role); err != nil {
			return err
		}
		clients[i].hc = &hc
		if len(seeded.IDs[role]) == 0 {
			return fmt.Errorf("no tasks are prepared for %s", role)
		}
	}
	var mu sync.Mutex
	var confirmed []string // "id\tkey"
	ctx := context.Background()
	request := func(phase string) func(int) sample {
		return func(i int) sample {
			user := i % len(clients)
			// Rotate so that every user gets the whole mix.
			user = (user + i/10) % len(clients)
			c, s := clients[user], sample{op: opFor(*mixSeed, i)}
			r := rand.New(rand.NewPCG(*mixSeed+7, uint64(i)))
			var resp response
			var err error
			key := fmt.Sprintf("load-%s-%s-%d", *run, phase, i)
			switch s.op {
			case opGet:
				ids := seeded.IDs[benchRoles[user]]
				resp, err = c.do(ctx, "GET", "/v1/tasks/"+ids[r.IntN(len(ids))], nil)
			case opSearch:
				q := url.Values{"q": {seedWords[r.IntN(len(seedWords))]}, "limit": {"20"}}
				resp, err = c.do(ctx, "GET", "/v1/memories?"+q.Encode(), nil)
			default:
				resp, err = c.do(ctx, "POST", "/v1/tasks", map[string]any{"type": "text.summarize", "space": "private",
					"instruction": "Shrň plán na víkend", "idempotency_key": key})
			}
			switch {
			case err != nil:
				var ne net.Error
				s.err, s.timeout = "transport", errors.As(err, &ne) && ne.Timeout() || strings.Contains(err.Error(), "Timeout")
			case resp.Status < 200 || resp.Status > 299:
				s.err = fmt.Sprintf("%d %s", resp.Status, resp.errorCode())
			case s.op == opCreate:
				var t struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(resp.Body, &t) != nil || t.ID == "" {
					s.err = "without ID"
					break
				}
				mu.Lock()
				confirmed = append(confirmed, t.ID+"\t"+key)
				mu.Unlock()
			}
			return s
		}
	}
	var warm loadReport
	if *warmup > 0 {
		ws, el := openLoop(int(*rate*warmup.Seconds()), *rate, request("warmup"))
		warm = aggregate(ws, *rate, el)
	}
	before, errBefore := processCPU()
	var typing []sample
	var beside sync.WaitGroup
	if *typingRate > 0 {
		beside.Go(func() {
			typing, _ = openLoop(int(*typingRate*duration.Seconds()), *typingRate, func(i int) sample {
				r := rand.New(rand.NewPCG(*mixSeed+11, uint64(i)))
				word := []rune(seedWords[r.IntN(len(seedWords))])
				q := url.Values{"q": {string(word[:2+r.IntN(len(word)-1)])}}
				resp, err := clients[i%len(clients)].do(ctx, "GET", "/v1/search?"+q.Encode(), nil)
				s := sample{op: opTyping}
				switch {
				case err != nil:
					s.err = "transport"
				case resp.Status != 200:
					s.err = fmt.Sprintf("%d %s", resp.Status, resp.errorCode())
				}
				return s
			})
		})
	}
	samples, elapsed := openLoop(int(*rate*duration.Seconds()), *rate, request("run"))
	after, errAfter := processCPU()
	rep := aggregate(samples, *rate, elapsed)
	if errBefore == nil && errAfter == nil {
		used := (after - before).Seconds()
		rep.GeneratorCPU = &generatorCPU{Seconds: used, AvgPercent: 100 * used / elapsed.Seconds()}
	}
	beside.Wait()
	if len(typing) > 0 {
		o := aggregate(typing, *typingRate, elapsed).Ops[opTyping]
		rep.Typing = &o
	}
	rep.addWarmup(warm)
	rep.Planned = duration.Seconds()
	f, err := os.Create(*idsFile)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, l := range confirmed {
		fmt.Fprintln(w, l)
	}
	if err := errors.Join(w.Flush(), f.Close()); err != nil {
		return err
	}
	out, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(*outFile, out, 0o600)
}
