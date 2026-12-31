package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPSIAndCancellation(t *testing.T) {
	if someAvg([]byte("some avg10=39.25 avg60=15.01 total=15\nfull avg10=13")) != 39.25 {
		t.Fatal("bad PSI sample")
	}
	if someAvg(nil) != 0 {
		t.Fatal("missing PSI must not suspend work")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	l := limiter{next: time.Now().Add(time.Hour), rate: 1}
	if !errors.Is(l.wait(ctx, BlockSize), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}
