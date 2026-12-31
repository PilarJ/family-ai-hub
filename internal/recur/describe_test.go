package recur

import (
	"errors"
	"testing"

	"familyhub/internal/domain"
)

func TestDescribe(t *testing.T) {
	until := Date{2026, 12, 24}
	work := []string{"mo", "tu", "we", "th", "fr"}
	for _, c := range []struct {
		r    Rule
		want string
	}{
		{Rule{Freq: "daily"}, "každý den"},
		{Rule{Freq: "daily", Interval: 3}, "každé 3 dny"},
		{Rule{Freq: "daily", Interval: 14, Count: 5}, "každých 14 dní, celkem 5×"},
		{Rule{Freq: "daily", Weekdays: []string{"sa", "su"}}, "každý den, jen v sobotu a v neděli"},
		{Rule{Freq: "weekly"}, "každý týden"},
		{Rule{Freq: "weekly", Weekdays: []string{"fr", "mo", "we"}}, "každý týden v pondělí, ve středu a v pátek"},
		{Rule{Freq: "weekly", Interval: 2, Weekdays: []string{"th"}}, "každé 2 týdny ve čtvrtek"},
		{Rule{Freq: "weekly", Interval: 6}, "každých 6 týdnů"},
		{Rule{Freq: "weekly", WeekParity: "even", Weekdays: []string{"tu"}}, "každý sudý týden v úterý"},
		{Rule{Freq: "weekly", WeekParity: "odd"}, "každý lichý týden"},
		{Rule{Freq: "monthly"}, "každý měsíc"},
		{Rule{Freq: "monthly", Interval: 3, MonthDays: []int{15, 1}}, "každé 3 měsíce 1. a 15. den"},
		{Rule{Freq: "monthly", MonthDays: []int{-1}}, "každý měsíc poslední den"},
		{Rule{Freq: "monthly", MonthDays: []int{-3}}, "každý měsíc 3. den od konce"},
		{Rule{Freq: "monthly", MonthDays: []int{-3, 1}}, "každý měsíc 1. den a 3. den od konce"},
		{Rule{Freq: "monthly", Weekdays: []string{"1mo"}}, "každý měsíc první pondělí"},
		{Rule{Freq: "monthly", Weekdays: []string{"2we", "-1fr"}}, "každý měsíc druhou středu a poslední pátek"},
		{Rule{Freq: "monthly", Weekdays: []string{"tu"}}, "každý měsíc v úterý"},
		{Rule{Freq: "monthly", Weekdays: []string{"fr"}, MonthDays: []int{13}}, "každý měsíc 13. den, jen v pátek"},
		{Rule{Freq: "monthly", Weekdays: work, SetPos: []int{-1}}, "každý měsíc poslední pracovní den"},
		{Rule{Freq: "monthly", Weekdays: []string{"tu", "we"}, SetPos: []int{3}}, "každý měsíc v úterý a ve středu, z nich jen 3."},
		{Rule{Freq: "yearly"}, "každý rok"},
		{Rule{Freq: "yearly", YearDates: []string{"11-01", "04-01"}}, "každý rok 1. dubna a 1. listopadu"},
		{Rule{Freq: "yearly", Months: []int{4, 11}, MonthDays: []int{1}}, "každý rok 1. dubna a 1. listopadu"},
		{Rule{Freq: "yearly", Interval: 2, Months: []int{3}}, "každé 2 roky v březnu"},
		{Rule{Freq: "yearly", Interval: 5}, "každých 5 let"},
		{Rule{Freq: "yearly", Months: []int{2}, MonthDays: []int{-1}}, "každý rok poslední den v únoru"},
		{Rule{Freq: "yearly", Months: []int{3}, Weekdays: []string{"-1su"}}, "každý rok poslední neděli v březnu"},
		{Rule{Freq: "yearly", Weekdays: []string{"20mo"}}, "každý rok 20. pondělí v roce"},
		{Rule{Freq: "yearly", MonthDays: []int{1}}, "každý rok 1. den, v každém měsíci"},
		{Rule{Freq: "weekly", Weekdays: []string{"mo"}, Months: []int{6, 9}, Until: &until}, "každý týden v pondělí, jen v červnu a září, do 24. prosince 2026"},
	} {
		if err := c.r.Validate(); err != nil {
			t.Errorf("%+v: %v", c.r, err)
		}
		if got := c.r.Describe(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.r, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	until := Date{2026, 1, 1}
	for _, r := range []Rule{
		{},
		{Freq: "hourly"},
		{Freq: "daily", Interval: -1},
		{Freq: "daily", Interval: maxInterval + 1},
		{Freq: "daily", Count: -1},
		{Freq: "daily", Count: 1, Until: &until},
		{Freq: "daily", Until: &Date{2026, 2, 30}},
		{Freq: "daily", Weekdays: []string{"1mo"}},
		{Freq: "monthly", Weekdays: []string{"6mo"}},
		{Freq: "monthly", Weekdays: []string{"0mo"}},
		{Freq: "monthly", Weekdays: []string{"pondeli"}},
		{Freq: "weekly", MonthDays: []int{1}},
		{Freq: "monthly", MonthDays: []int{32}},
		{Freq: "monthly", MonthDays: make([]int, maxList+1)},
		{Freq: "monthly", Months: []int{0}},
		{Freq: "monthly", SetPos: []int{1}},
		{Freq: "monthly", MonthDays: []int{1}, SetPos: []int{0}},
		{Freq: "monthly", YearDates: []string{"04-01"}},
		{Freq: "yearly", YearDates: []string{"02-30"}},
		{Freq: "yearly", YearDates: []string{"4-1"}},
		{Freq: "yearly", YearDates: []string{"04-01"}, Months: []int{4}},
		{Freq: "daily", WeekParity: "even"},
		{Freq: "weekly", WeekParity: "both"},
		{Freq: "weekly", Interval: 2, WeekParity: "even"},
		{Freq: "weekly", WeekStart: "xx"},
	} {
		if err := r.Validate(); !errors.Is(err, domain.ErrInvalid) || err.Error() == domain.ErrInvalid.Error() {
			t.Errorf("%+v: %v", r, err)
		}
	}
}

func TestInterval(t *testing.T) {
	for _, c := range []struct {
		iv               Interval
		done, next, text string
	}{
		{Interval{Days: 90}, "2026-01-15", "2026-04-15", "90 dní po dokončení"},
		{Interval{Days: 1}, "2026-12-31", "2027-01-01", "1 den po dokončení"},
		{Interval{Weeks: 2}, "2026-03-20", "2026-04-03", "2 týdny po dokončení"},
		{Interval{Months: 1}, "2026-01-31", "2026-02-28", "1 měsíc po dokončení"},
		{Interval{Months: 1}, "2028-01-31", "2028-02-29", "1 měsíc po dokončení"},
		{Interval{Months: 15}, "2026-11-30", "2028-02-29", "15 měsíců po dokončení"},
		{Interval{Years: 1}, "2028-02-29", "2029-02-28", "1 rok po dokončení"},
		{Interval{Years: 5, Months: 1, Days: 3}, "2026-01-31", "2031-03-03", "5 let, 1 měsíc a 3 dny po dokončení"},
	} {
		if err := c.iv.Validate(); err != nil {
			t.Error(err)
		}
		if got := c.iv.Next(day(t, c.done)); got.String() != c.next {
			t.Errorf("%+v from %s: %s, want %s", c.iv, c.done, got, c.next)
		}
		if got := c.iv.Describe(); got != c.text {
			t.Errorf("%q, want %q", got, c.text)
		}
	}
	for _, iv := range []Interval{{}, {Days: -1}, {Days: 1, Months: -1}, {Years: 1000}} {
		if err := iv.Validate(); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%+v: %v", iv, err)
		}
	}
}
