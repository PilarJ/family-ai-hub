package procstat

import (
	"runtime"
	"testing"
)

func TestParseStatus(t *testing.T) {
	rss, peak, ok := parseStatus("Name:\thubd\nVmHWM:\t    2048 kB\nVmRSS:\t    1024 kB\nThreads:\t4\n")
	if !ok || rss != 1024*1024 || peak != 2048*1024 {
		t.Fatalf("rss=%d peak=%d ok=%v", rss, peak, ok)
	}
	for _, bad := range []string{"", "Name:\thubd\n", "VmRSS:\nVmHWM:\tx kB\n"} {
		if _, _, ok := parseStatus(bad); ok {
			t.Errorf("parseStatus(%q) reported ok", bad)
		}
	}
}

func TestMemoryOnlyWhereProcExists(t *testing.T) {
	_, _, ok := Memory()
	if ok != (runtime.GOOS == "linux") {
		t.Fatalf("ok=%v on %s", ok, runtime.GOOS)
	}
}
