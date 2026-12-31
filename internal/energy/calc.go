// Planning of appliance runs. Pure calculation: no I/O and no clock.
package energy

import (
	"math"
	"slices"
	"strings"
	"time"
)

const (
	step     = 15 * time.Minute
	stepHour = 0.25
	// An alternative starting this many steps away is preferred.
	altDistance = 4
)

// Segment is one part of the load of an appliance.
type Segment struct {
	Minutes int     `json:"minutes" desc:"Délka úseku v minutách." min:"1" max:"1440"`
	KW      float64 `json:"kw" desc:"Průměrný příkon v úseku v kW." min:"0.01" max:"50"`
}

// Appliance is what a run needs from the house.
type Appliance struct {
	ID      string
	Name    string
	Phase   string // L1, L2, L3, 3f or "" = not known
	Profile []Segment
	MinRun  int // minutes; a shorter profile keeps its last load that long
}

// minutes is the load of every minute of a run.
func (a Appliance) minutes() (minute []float64) {
	for _, s := range a.Profile {
		for range s.Minutes {
			minute = append(minute, s.KW)
		}
	}
	if len(minute) == 0 {
		return nil
	}
	for last := minute[len(minute)-1]; len(minute) < a.MinRun; {
		minute = append(minute, last)
	}
	return minute
}

// loads gives the average and the peak load of every quarter hour of a run.
func (a Appliance) loads() (avg, peak []float64) {
	minute := a.minutes()
	for i := 0; i < len(minute); i += 15 {
		part := minute[i:min(i+15, len(minute))]
		var sum float64
		for _, v := range part {
			sum += v
		}
		avg, peak = append(avg, sum/15), append(peak, slices.Max(part))
	}
	return avg, peak
}

// Duration of one run, in whole quarter hours.
func (a Appliance) Duration() time.Duration {
	avg, _ := a.loads()
	return time.Duration(len(avg)) * step
}

// Busy is a run that is planned already.
type Busy struct {
	Appliance Appliance
	Start     time.Time
}

// Inputs of one question. A nil pointer and an uncovered time mean "not known",
// never zero.
type Inputs struct {
	From, Deadline time.Time
	Chain          []Appliance // in this order
	Gap            time.Duration
	// Starts fixes when the first len(Starts) runs of the chain begin.
	Starts       []time.Time
	Busy         []Busy
	Buy, Sell    []Point // final price, CZK/kWh
	PV           []Point // forecast, kW
	BaseKW       *float64
	PhaseKW      [3]*float64 // what each phase draws without the chain
	TotalKW      *float64    // the most the house may draw from the grid
	PhaseLimitKW *float64
	BatteryKWh   float64 // stored energy above the reserve
	BatteryKW    float64 // the most the battery gives
	// Surplus: the cost takes the own production into account. Otherwise it is
	// what the run would cost if everything came from the grid.
	Surplus bool

	// course is the load of every minute of the Busy runs.
	course [][]float64
}

// Run of one appliance within a window.
type Run struct {
	Appliance string    `json:"appliance"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
}

// Window is one way to run the whole chain.
type Window struct {
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Runs       []Run     `json:"runs"`
	CostCZK    *float64  `json:"cost_czk,omitempty"`
	SurplusKWh *float64  `json:"surplus_kwh,omitempty"` // own production used
}

// Outcome of the calculation.
type Outcome struct {
	Best, Alternative, Nearest *Window
	// Blocked says what ruled out some starts: phase, total, balance, overlap, time.
	Blocked []string
}

type cell struct {
	ok            bool
	cost, surplus float64
	priced, known bool    // cost and surplus are known
	extra         float64 // kWh the run takes of the battery over what house and confirmed runs take
}

func at(points []Point, t time.Time) (float64, bool) {
	for _, p := range points {
		if !t.Before(p.From) && t.Before(p.To) {
			return p.V, true
		}
	}
	return 0, false
}

func phaseShare(phase string, i int, kw float64) float64 {
	switch phase {
	case "L1", "L2", "L3":
		if phase[1]-'1' == byte(i) {
			return kw
		}
		return 0
	case "3f":
		return kw / 3
	}
	return kw // unknown phase: it may be any of them
}

// cuts splits [from, to) at every whole minute, where the load may change, at
// the minutes of a confirmed run that began between two, and at every boundary
// of a price or of the forecast.
func (in *Inputs) cuts(from, to time.Time) []time.Time {
	var out []time.Time
	out = append(out, from)
	for t := from.Truncate(time.Minute).Add(time.Minute); t.Before(to); t = t.Add(time.Minute) {
		out = append(out, t)
	}
	for i, b := range in.Busy {
		if b.Start.Equal(b.Start.Truncate(time.Minute)) {
			continue
		}
		for m := range len(in.course[i]) + 1 {
			if edge := b.Start.Add(time.Duration(m) * time.Minute); edge.After(from) && edge.Before(to) {
				out = append(out, edge)
			}
		}
	}
	for _, points := range [][]Point{in.Buy, in.Sell, in.PV} {
		for _, p := range points {
			for _, edge := range [2]time.Time{p.From, p.To} {
				if edge.After(from) && edge.Before(to) {
					out = append(out, edge)
				}
			}
		}
	}
	out = append(out, to)
	slices.SortFunc(out, time.Time.Compare)
	return slices.CompactFunc(out, time.Time.Equal)
}

// running is what the confirmed runs draw at the moment t, by the course of
// their profiles. Money and energy go by this; limits by the peaks of occupied.
func (in *Inputs) running(t time.Time) (kw float64) {
	for i, b := range in.Busy {
		if d := t.Sub(b.Start); d >= 0 && int(d/time.Minute) < len(in.course[i]) {
			kw += in.course[i][int(d/time.Minute)]
		}
	}
	return kw
}

// occupied is what the confirmed runs may draw at most during the quarter beginning at t,
// with own saying whether one of them holds the appliance a. A moved run need
// not begin on a quarter hour: every quarter of it that reaches in counts.
func (in *Inputs) occupied(t time.Time, a Appliance) (kw float64, phase [3]float64, own bool) {
	for _, b := range in.Busy {
		_, bp := b.Appliance.loads()
		var load float64
		var taken bool
		for i, v := range bp {
			from := b.Start.Add(time.Duration(i) * step)
			if from.Before(t.Add(step)) && from.Add(step).After(t) {
				load, taken = max(load, v), true
			}
		}
		if !taken {
			continue
		}
		own = own || b.Appliance.ID == a.ID && (a.ID != "" || b.Appliance.Name == a.Name)
		kw += load
		for p := range 3 {
			phase[p] += phaseShare(b.Appliance.Phase, p, load)
		}
	}
	return kw, phase, own
}

// short is what the grid limit leaves to the battery with kw drawn besides the
// house, during the quarter beginning at t. A forecast with a hole gives nothing.
func (in *Inputs) short(t time.Time, to time.Time, kw float64) float64 {
	need := kw - *in.TotalKW
	if in.BaseKW != nil {
		need += *in.BaseKW
	}
	cuts := in.cuts(t, to)
	// The least the roof gives during the quarter.
	pv := math.Inf(1)
	for _, from := range cuts[:len(cuts)-1] {
		v, ok := at(in.PV, from)
		if !ok {
			return max(0, need)
		}
		pv = min(pv, v)
	}
	return max(0, need-pv)
}

// drain is what one quarter takes of the battery without the chain: kw are the
// confirmed runs in it. The house alone gets no more than the battery gives; the
// rest comes from the grid over the limit, which nothing here can change.
func (in *Inputs) drain(t, to time.Time, kw float64) float64 {
	need := in.short(t, to, kw)
	if kw == 0 {
		return min(need, in.BatteryKW)
	}
	return need
}

// ledger is what house and confirmed runs take of the battery from now on:
// sums[i] kWh in the first i quarters, up to end or the last confirmed run,
// whichever is later. The house counts in every quarter, also between runs.
// Charging in between is not counted on.
func (in *Inputs) ledger(end time.Time) (sums []float64, busyEnd time.Time) {
	for _, b := range in.Busy {
		if e := b.Start.Add(b.Appliance.Duration()); e.After(busyEnd) {
			busyEnd = e
		}
	}
	if busyEnd.After(end) {
		end = busyEnd
	}
	sums = []float64{0}
	for t := in.From.Truncate(step); in.TotalKW != nil && t.Before(end); t = t.Add(step) {
		kw, _, _ := in.occupied(t, Appliance{})
		from := t
		if in.From.After(from) {
			from = in.From // what is gone is in the charge as it is now
		}
		sums = append(sums, sums[len(sums)-1]+in.drain(from, t.Add(step), kw)*t.Add(step).Sub(from).Hours())
	}
	return sums, busyEnd
}

// evaluate one appliance starting at start.
func (in *Inputs) evaluate(a Appliance, minute, peak []float64, start time.Time, blocked map[string]bool) cell {
	c := cell{ok: true, priced: true, known: true}
	for k := range peak {
		t := start.Add(time.Duration(k) * step)
		busyKW, busyPhase, own := in.occupied(t, a)
		if own {
			blocked["overlap"] = true
			return cell{}
		}
		end := t.Add(time.Duration(min(15, len(minute)-k*15)) * time.Minute)
		// The stretches of this quarter in which load, prices and forecast stand still.
		cuts := in.cuts(t, end)
		if in.PhaseLimitKW != nil {
			for p := range 3 {
				load := busyPhase[p] + phaseShare(a.Phase, p, peak[k])
				if in.PhaseKW[p] != nil {
					load += max(0, *in.PhaseKW[p])
				}
				if load > *in.PhaseLimitKW+1e-9 {
					blocked["phase"] = true
					return cell{}
				}
			}
		}
		if in.TotalKW != nil {
			need := in.short(t, end, busyKW+peak[k])
			// House and confirmed runs are in the ledger; only the rest is the run's.
			if extra := need - in.drain(t, end, busyKW); extra > 1e-9 {
				switch {
				// Without the load of the house nobody can tell what is left of the battery.
				case in.BaseKW == nil && in.BatteryKWh > 0:
					blocked["balance"] = true
					return cell{}
				case need > in.BatteryKW+1e-9:
					blocked["total"] = true
					return cell{}
				}
				c.extra += extra * stepHour
			}
		}
		// Prices and forecast change at their own times, so cost goes by stretches.
		for i, now := range cuts[:len(cuts)-1] {
			kw := minute[int(now.Sub(start)/time.Minute)]
			hours := cuts[i+1].Sub(now).Hours()
			others := in.running(now)
			var used float64
			sun, sunKnown := at(in.PV, now)
			if sunKnown && in.BaseKW != nil {
				used = min(kw, max(0, sun-*in.BaseKW-others))
				c.surplus += used * hours
			} else {
				c.known = false
			}
			buy, ok := at(in.Buy, now)
			c.priced = c.priced && ok
			if !in.Surplus {
				c.cost += kw * hours * buy
				continue
			}
			sell, sellKnown := at(in.Sell, now)
			if !sunKnown || in.BaseKW == nil || (used > 0 && !sellKnown) {
				c.priced = false
				continue
			}
			// What is taken from the surplus is not sold.
			c.cost += (kw-used)*hours*buy + used*hours*sell
		}
	}
	return c
}

// way is the chain from one of its runs on, begun at a given quarter.
type way struct {
	cost float64 // score of this run and of those after it
	// need is what they take of the battery on top of the ledger, plus the
	// ledger until the last of all is over. free: they take nothing on top, so
	// nothing has to fit.
	need  float64
	free  bool
	start int
	rest  *way
}

// sooner compares the starts of two chains, run by run.
func (w *way) sooner(o *way) bool {
	for ; w != nil && o != nil; w, o = w.rest, o.rest {
		if w.start != o.start {
			return w.start < o.start
		}
	}
	return false
}

func (w *way) starts() (out []int) {
	for ; w != nil; w = w.rest {
		out = append(out, w.start)
	}
	return out
}

// noWorse: whatever can come before o can come before w, at no higher a score.
func (w *way) noWorse(o *way) bool {
	return w.cost <= o.cost+1e-9 && w.need <= o.need+1e-9 && (w.free || !o.free)
}

// keep adds a continuation to those worth keeping. Of equal ones the sooner stays.
func keep(list []*way, w *way) []*way {
	for _, o := range list {
		if o.noWorse(w) && (!w.noWorse(o) || !w.sooner(o)) {
			return list
		}
	}
	return append(slices.DeleteFunc(list, w.noWorse), w)
}

// placeable: the runs fit one after another, whatever the battery says.
func placeable(cells [][]cell, lens []int, gap int) bool {
	s := 0
	for i := range cells {
		for s < len(cells[i]) && !cells[i][s].ok {
			s++
		}
		if s >= len(cells[i]) {
			return false
		}
		s += lens[i] + gap
	}
	return len(cells) > 0
}

// Plan finds the cheapest window, another one and the nearest possible one.
func Plan(in Inputs) Outcome {
	in.course = make([][]float64, len(in.Busy))
	for i, b := range in.Busy {
		in.course[i] = b.Appliance.minutes()
	}
	t0 := in.From.Truncate(step)
	if t0.Before(in.From) {
		t0 = t0.Add(step)
	}
	n := int(in.Deadline.Sub(t0) / step)
	gap := int((in.Gap + step - 1) / step)
	blocked := map[string]bool{}
	m := len(in.Chain)
	lens, cells := make([]int, m), make([][]cell, m)
	for i, a := range in.Chain {
		minute := a.minutes()
		_, peak := a.loads()
		lens[i] = len(peak)
		cells[i] = make([]cell, max(0, n-len(peak)+1))
		for s := range cells[i] {
			start := t0.Add(time.Duration(s) * step)
			if i < len(in.Starts) && !start.Equal(in.Starts[i]) {
				continue
			}
			cells[i][s] = in.evaluate(a, minute, peak, start, blocked)
		}
	}
	// A chain that takes of the battery has to fit into it together with all
	// that house and confirmed runs take from now until the last of them ends.
	sums, busyEnd := in.ledger(in.Deadline)
	fits := func(need float64, free bool) bool { return free || need <= in.BatteryKWh+1e-9 }
	// untilLast is the ledger from now until the chain whose last run ends with
	// quarter end, and every confirmed run, is over.
	untilLast := func(end int) float64 {
		if in.TotalKW == nil {
			return 0
		}
		last := t0.Add(time.Duration(end) * step)
		if busyEnd.After(last) {
			last = busyEnd
		}
		return sums[int((last.Sub(in.From.Truncate(step))+step-1)/step)]
	}

	// chains gives for every start of the first run the continuations worth
	// keeping: none of them is both dearer by the score and harder on the battery
	// than another. The cheapest one alone may not fit where a dearer one does.
	// allowed, when given, narrows the starts of the i-th run.
	chains := func(score func(cell) float64, allowed func(i, s int) bool) [][][]*way {
		layers := make([][][]*way, m)
		var later [][]*way
		for i := m - 1; i >= 0; i-- {
			ways := make([][]*way, len(cells[i]))
			var rest []*way // of the runs after this one, at every start late enough
			j := len(later) - 1
			for s := len(ways) - 1; s >= 0; s-- {
				for ; j >= 0 && j >= s+lens[i]+gap; j-- {
					for _, w := range later[j] {
						rest = keep(rest, w)
					}
				}
				c := cells[i][s]
				if !c.ok || allowed != nil && !allowed(i, s) {
					continue
				}
				v := score(c)
				if math.IsInf(v, 1) {
					continue
				}
				add := func(after *way, cost, need float64, free bool) {
					need, free = need+c.extra, free && c.extra <= 1e-9
					if fits(need, free) {
						ways[s] = append(ways[s], &way{cost: v + cost, need: need, free: free, start: s, rest: after})
					}
				}
				if i == m-1 {
					add(nil, 0, untilLast(s+lens[i]), true)
					continue
				}
				for _, w := range rest {
					add(w, w.cost, w.need, w.free)
				}
			}
			layers[i], later = ways, ways
		}
		return layers
	}
	window := func(starts []int) *Window {
		w := &Window{}
		var cost, surplus float64
		priced, known := true, true
		for i, s := range starts {
			c := cells[i][s]
			start := t0.Add(time.Duration(s) * step)
			w.Runs = append(w.Runs, Run{in.Chain[i].Name, start, start.Add(time.Duration(lens[i]) * step)})
			cost, surplus = cost+c.cost, surplus+c.surplus
			priced, known = priced && c.priced, known && c.known
		}
		w.Start, w.End = w.Runs[0].Start, w.Runs[len(w.Runs)-1].End
		if priced {
			v := math.Round(cost*100) / 100
			w.CostCZK = &v
		}
		if known {
			v := math.Round(surplus*100) / 100
			w.SurplusKWh = &v
		}
		return w
	}
	// pick is the best of all starts, the earlier of equals; skip leaves out
	// those too near to one already taken.
	pick := func(ways [][]*way, skip *way, distance int) (found *way) {
		for s, list := range ways {
			if skip != nil && max(s-skip.start, skip.start-s) < distance {
				continue
			}
			for _, w := range list {
				if found == nil || w.cost < found.cost-1e-9 || w.start == found.start && w.cost <= found.cost+1e-9 && w.sooner(found) {
					found = w
				}
			}
		}
		return found
	}

	// other is the best chain unlike the best one by the score: a first start
	// an hour or more away says the most, then any other first start, then the
	// same one followed differently. There is none only when nothing else can be
	// done.
	other := func(score func(cell) float64, ways [][]*way, best *way) []int {
		found := pick(ways, best, altDistance)
		if found == nil {
			found = pick(ways, best, 1)
		}
		if found == nil {
			// Every chain unlike the best leaves it at some later run first.
			taken := best.starts()
			for i := 1; i < m; i++ {
				w := pick(chains(score, func(k, s int) bool { return k > i || (s == taken[k]) == (k < i) })[0], nil, 0)
				if w != nil && (found == nil || w.cost < found.cost-1e-9 || w.cost <= found.cost+1e-9 && w.sooner(found)) {
					found = w
				}
			}
		}
		return found.starts()
	}

	// nearest takes run by run the earliest start after which the rest can still
	// be done. The ways must be those that are easiest on the battery.
	nearest := func(layers [][][]*way) (starts []int) {
		var from int
		var extra float64
		for i := range layers {
			s := slices.IndexFunc(layers[i][min(from, len(layers[i])):], func(list []*way) bool {
				return slices.ContainsFunc(list, func(w *way) bool { return fits(w.need+extra, w.free && extra <= 1e-9) })
			})
			if s < 0 {
				return nil
			}
			s += from
			starts, extra, from = append(starts, s), extra+cells[i][s].extra, s+lens[i]+gap
		}
		return starts
	}

	var out Outcome
	if starts := nearest(chains(func(cell) float64 { return 0 }, nil)); starts != nil {
		out.Nearest = window(starts)
		byCost := func(c cell) float64 {
			if !c.priced {
				return math.Inf(1)
			}
			return c.cost
		}
		// With no price: the most of the own production.
		byProduction := func(c cell) float64 { return -c.surplus }
		score := byCost
		ways := chains(score, nil)[0]
		if pick(ways, nil, 0) == nil {
			score = byProduction
			ways = chains(score, nil)[0]
		}
		best := pick(ways, nil, 0)
		out.Best = window(best.starts())
		alt := other(score, ways, best)
		if alt == nil {
			// Nothing else has a price; something else may still be possible.
			alt = other(byProduction, chains(byProduction, nil)[0], best)
		}
		if alt != nil {
			out.Alternative = window(alt)
		}
	} else {
		if placeable(cells, lens, gap) {
			blocked["total"] = true // the battery does not last for any of them
		}
		var sum int
		for _, l := range lens {
			sum += l + gap
		}
		if m > 0 && sum-gap > n {
			blocked["time"] = true
		}
	}
	for k := range blocked {
		out.Blocked = append(out.Blocked, k)
	}
	slices.SortFunc(out.Blocked, strings.Compare)
	return out
}
