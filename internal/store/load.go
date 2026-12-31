package store

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// During live maintenance, back off if Linux reports sustained CPU, memory
// or I/O stalls. This is best effort: some kernels do not expose PSI.
func stalled() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	for _, r := range []struct {
		resource  string
		threshold float64
	}{{"cpu", 60}, {"memory", 10}, {"io", 25}} {
		b, err := os.ReadFile("/proc/pressure/" + r.resource)
		if err != nil {
			continue
		}
		if someAvg(b) >= r.threshold {
			return true
		}
	}
	return false
}
func someAvg(data []byte) float64 {
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "some" && strings.HasPrefix(f[1], "avg10=") {
			v, _ := strconv.ParseFloat(strings.TrimPrefix(f[1], "avg10="), 64)
			return v
		}
	}
	return 0
}

type limiter struct {
	next, check time.Time
	rate        int
	adaptive    bool
	paused      func(bool)
}

func (l *limiter) wait(ctx context.Context, n int) error {
	if l.adaptive && time.Now().After(l.check) {
		for stalled() {
			if l.paused != nil {
				l.paused(true)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
		if l.paused != nil {
			l.paused(false)
		}
		l.check = time.Now().Add(2 * time.Second)
	}
	if l.rate > 0 && n > 0 {
		if delay := time.Until(l.next); delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		l.next = time.Now().Add(time.Duration(n) * time.Second / time.Duration(int64(l.rate)<<20))
	}
	return ctx.Err()
}
