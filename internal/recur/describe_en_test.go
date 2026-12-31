package recur

import "testing"

func TestDescribeEnglish(t *testing.T) {
	until := Date{2026, 12, 24}
	work := []string{"mo", "tu", "we", "th", "fr"}
	for _, c := range []struct {
		r    Rule
		want string
	}{
		{Rule{Freq: "daily"}, "every day"},
		{Rule{Freq: "daily", Interval: 3, Count: 5}, "every 3 days, 5 times"},
		{Rule{Freq: "daily", Weekdays: []string{"su", "sa"}}, "every day, only on Saturday and Sunday"},
		{Rule{Freq: "weekly", Weekdays: []string{"fr", "mo", "we"}}, "every week on Monday, Wednesday and Friday"},
		{Rule{Freq: "weekly", WeekParity: "even", Weekdays: []string{"tu"}}, "every even week on Tuesday"},
		{Rule{Freq: "monthly", Interval: 3, MonthDays: []int{15, 1}}, "every 3 months on the 1st and 15th day"},
		{Rule{Freq: "monthly", MonthDays: []int{-3, 22}}, "every month on the 22nd and 3rd from last day"},
		{Rule{Freq: "monthly", Weekdays: []string{"2we", "-1fr"}}, "every month on the second Wednesday and the last Friday"},
		{Rule{Freq: "monthly", Weekdays: []string{"fr"}, MonthDays: []int{13}}, "every month on the 13th day, only on Friday"},
		{Rule{Freq: "monthly", Weekdays: work, SetPos: []int{-1}}, "every month on the last working day"},
		{Rule{Freq: "monthly", Weekdays: []string{"tu", "we"}, SetPos: []int{3}}, "every month on Tuesday and Wednesday, only the 3rd of those"},
		{Rule{Freq: "yearly", YearDates: []string{"11-01", "04-01"}}, "every year on 1 April and 1 November"},
		{Rule{Freq: "yearly", Interval: 2, Months: []int{3}}, "every 2 years in March"},
		{Rule{Freq: "yearly", Months: []int{2}, MonthDays: []int{-1}}, "every year on the last day of February"},
		{Rule{Freq: "yearly", Months: []int{3}, Weekdays: []string{"-1su"}}, "every year on the last Sunday of March"},
		{Rule{Freq: "yearly", Weekdays: []string{"20mo"}}, "every year on the 20th Monday of the year"},
		{Rule{Freq: "yearly", MonthDays: []int{1}}, "every year on the 1st day of every month"},
		{Rule{Freq: "weekly", Weekdays: []string{"mo"}, Months: []int{6, 9}, Until: &until}, "every week on Monday, only in June and September, until 24 December 2026"},
	} {
		if err := c.r.Validate(); err != nil {
			t.Errorf("%+v: %v", c.r, err)
		}
		if got := c.r.describeEnglish(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.r, got, c.want)
		}
	}
	for iv, want := range map[Interval]string{
		{Days: 1}:                      "1 day after completion",
		{Weeks: 2}:                     "2 weeks after completion",
		{Years: 5, Months: 1, Days: 3}: "5 years, 1 month and 3 days after completion",
	} {
		if got := iv.describeEnglish(); got != want {
			t.Errorf("%+v: %q, want %q", iv, got, want)
		}
	}
}
