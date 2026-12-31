package metrics

import (
	"os"
	"testing"
	"time"
)

func TestZZTiming(t *testing.T) {
	since := func(name string, f func() any) {
		s := time.Now()
		r := f()
		t.Logf("%-20s %6dms %v", name, time.Since(s).Milliseconds(), r)
	}
	for range 2 {
		since("read", func() any { _, err := Read("/proc"); return err })
		since("stall", func() any { return memStall("/proc/pressure/memory") })
		since("blocked", func() any { return blocked("/proc") })
		m, _ := os.ReadFile("/proc/self/mounts")
		since("disks", func() any { return disks(realMounts(string(m))) })
	}
}
