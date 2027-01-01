package main

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFormatDuration(test *testing.T) {
	for seconds, want := range map[int]string{
		-5: "0 minutes", 59: "0 minutes", 60: "1 minute", 3600: "1 hour", 90000: "1 day, 1 hour",
		273120: "3 days, 3 hours, 52 minutes", 86460: "1 day, 1 minute",
	} {
		if got := formatDuration(seconds); got != want {
			test.Errorf("%d: got %q, want %q", seconds, got, want)
		}
	}
}

func TestCPUBusyPercent(test *testing.T) {
	before := "cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1 2 3\n"
	after := "cpu  150 0 125 750 175 0 0 0 0 0\ncpu0 1 2 3\n"
	if got := cpuBusyPercent(before, after); got == nil || *got != 38 {
		test.Errorf("got %v, want 38", got)
	}
	if cpuBusyPercent(before, before) != nil || cpuBusyPercent("", after) != nil {
		test.Error("unusable samples must be unavailable")
	}
}

func TestMemoryUsedPercent(test *testing.T) {
	if got := memoryUsedPercent("MemTotal:  1000 kB\nMemFree: 5 kB\nMemAvailable:  250 kB\n"); got == nil || *got != 75 {
		test.Errorf("got %v, want 75", got)
	}
	if memoryUsedPercent("MemTotal: 1000 kB\n") != nil {
		test.Error("missing MemAvailable must be unavailable")
	}
}

func TestTailLines(test *testing.T) {
	path := filepath.Join(test.TempDir(), "access.log")
	writeTestFile(test, path, strings.Repeat("filler\n", logReadBytes)+"bad \xff byte\r\nlast", 0o644)
	if got, want := TailLines(path, 2), []string{"bad \uFFFD byte", "last"}; !reflect.DeepEqual(got, want) {
		test.Errorf("got %q, want %q", got, want)
	}
	if got := TailLines(path, 1_000_000); len(got) > logReadBytes {
		test.Errorf("read %d lines, more than the byte limit allows", len(got))
	}
	if got := TailLines(path+".missing", 2); got == nil || len(got) != 0 {
		test.Errorf("got %#v, want an empty slice", got)
	}
}
