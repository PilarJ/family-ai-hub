package gateway

import "testing"

func TestStrictCleanLeavesNothingUnseen(t *testing.T) {
	in := "a\ufe01\u3164\u2028\u202e\U000E0041b 1\u00a0000\u2800Kč"
	if got := clean(in, &redactor{}, 100, true); got != "ab 1 000 Kč" {
		t.Errorf("%q", got)
	}
}
