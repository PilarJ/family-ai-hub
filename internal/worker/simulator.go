package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// Simulator is the demo stand-in for Claude Code. It reads the demo
// configuration and never writes anything.
type Simulator struct {
	Dir       string
	Policy    Policy
	SlowDelay time.Duration // [demo:slow], 20 s when zero
}

const demoAutomationID = "demo_water_heater"

var demoTime = regexp.MustCompile(`at: "(\d\d):(\d\d:\d\d)"`)

// Handle is a Handler for OpPropose.
func (s *Simulator) Handle(ctx context.Context, a *domain.Assignment, r Reporter) (result domain.WorkResult) {
	defer func() { result.Demo = true }() // also beside a hub that is not a demo
	if a.Operation != domain.OpPropose || (a.Type != domain.TaskHAPropose && a.Type != domain.TaskTextSummarize) {
		return failed("unsupported", i18n.T("Simulátor tento typ úkolu neumí."))
	}
	if strings.Contains(a.Instruction, "[demo:slow]") {
		delay := s.SlowDelay
		if delay == 0 {
			delay = 20 * time.Second
		}
		select {
		case <-ctx.Done():
			return domain.WorkResult{}
		case <-time.After(delay):
		}
	}
	if a.Type == domain.TaskTextSummarize {
		return summarize(a.Instruction)
	}

	root, err := os.OpenRoot(s.Dir)
	if err != nil {
		return failed("demo_config_missing", i18n.T("Složku s demo konfigurací nelze otevřít."))
	}
	defer root.Close()
	state, err := readFile(root, "automations.yaml", domain.MaxProposalBytes/2)
	if err != nil || state.content == nil {
		return failed("demo_config_missing", i18n.T("V demo konfiguraci chybí automations.yaml."))
	}
	before := *state.content
	after, hour, ok := shiftHeater(before)
	if !ok {
		return failed("demo_config_missing", i18n.T("V demo konfiguraci chybí automatizace ohřevu vody."))
	}
	if strings.Contains(a.Instruction, "[demo:invalid]") {
		after += i18n.T("- id: demo_invalid\n  alias: \"neuzavřený text\n")
	}
	for _, marker := range []string{"[demo:apply-fail]", "[demo:rollback-fail]"} {
		if strings.Contains(a.Instruction, marker) {
			after = strings.TrimRight(after, "\n") + "\n# " + marker + "\n"
		}
	}
	r.Phase(ctx, "validating")
	files := []domain.FileChange{{Path: "automations.yaml", Before: &before, After: &after}}
	v := s.Policy.Validate(files)
	if invalid(v) {
		res := failed("validation_failed", i18n.T("Návrh neprošel kontrolou: ")+problems(v))
		res.Validation = &v
		return res
	}
	return proposal(s.Policy, files, v, fmt.Sprintf(i18n.T("Demo návrh: začátek ohřevu vody přesunut na %02d hodin, minimální doba běhu zůstává."), hour))
}

// shiftHeater moves the start of the demo water heater automation by one hour.
func shiftHeater(s string) (string, int, bool) {
	start := strings.Index(s, "- id: "+demoAutomationID+"\n")
	if start < 0 {
		return "", 0, false
	}
	end := len(s)
	if next := strings.Index(s[start+1:], "\n- "); next >= 0 {
		end = start + 1 + next
	}
	m := demoTime.FindStringSubmatchIndex(s[start:end])
	if m == nil {
		return "", 0, false
	}
	hour, _ := strconv.Atoi(s[start+m[2] : start+m[3]])
	hour = (hour + 1) % 24
	return s[:start+m[2]] + fmt.Sprintf("%02d", hour) + s[start+m[3]:], hour, true
}

// summarize is deterministic: the first words of the text and its size.
func summarize(text string) domain.WorkResult {
	text = strings.TrimSpace(strings.ReplaceAll(text, "[demo:slow]", ""))
	words := strings.Fields(text)
	head := words
	if len(head) > 30 {
		head = head[:30]
	}
	summary := strings.Join(head, " ")
	if len(words) > len(head) {
		summary += " …"
	}
	out, _ := json.Marshal(map[string]int{"words": len(words), "characters": utf8.RuneCountInString(text)})
	return domain.WorkResult{Outcome: domain.OutcomeCompleted, Summary: i18n.T("Demo shrnutí: ") + summary, Output: out}
}
