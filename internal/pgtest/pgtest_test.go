package pgtest

import (
	"testing"
	"time"
)

type fakeDeadline struct {
	d  time.Time
	ok bool
}

func (f fakeDeadline) Deadline() (time.Time, bool) { return f.d, f.ok }

func deadlineOf(t *testing.T, f fakeDeadline, now time.Time) time.Time {
	t.Helper()
	ctx, cancel := contextUntil(f, now)
	defer cancel()
	d, ok := ctx.Deadline()
	if !ok {
		t.Fatal("Context returned a context without a deadline")
	}
	return d
}

// The setup budget follows the test's deadline, not a fixed 30s (nagus-63t).
func TestContextEndsAMarginBeforeTheTestDeadline(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	testEnd := now.Add(10 * time.Minute)
	got := deadlineOf(t, fakeDeadline{testEnd, true}, now)
	if want := testEnd.Add(-DeadlineMargin); !got.Equal(want) {
		t.Fatalf("deadline = %v, want %v (test deadline minus margin)", got, want)
	}
}

func TestContextWithoutATestDeadlineUsesTheFallback(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	got := deadlineOf(t, fakeDeadline{}, now)
	if want := now.Add(FallbackBudget); !got.Equal(want) {
		t.Fatalf("deadline = %v, want %v (fallback budget)", got, want)
	}
}

func TestContextNearTheTestDeadlineIsNotAlreadyExpired(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	got := deadlineOf(t, fakeDeadline{now.Add(time.Second), true}, now)
	if !got.After(now) {
		t.Fatalf("deadline = %v, not after now %v", got, now)
	}
}

// Through the exported entry point with the real *testing.T: the context
// never outlives the test, and without a test deadline it gets the fallback.
func TestContextOnARealTest(t *testing.T) {
	ctx, cancel := Context(t)
	defer cancel()
	d, ok := ctx.Deadline()
	if !ok {
		t.Fatal("no deadline")
	}
	td, has := t.Deadline()
	if has && d.After(td) {
		t.Fatalf("context deadline %v is after the test deadline %v", d, td)
	}
	if !has && time.Until(d) < FallbackBudget-time.Minute {
		t.Fatalf("context deadline %v is shorter than the fallback budget", d)
	}
}
