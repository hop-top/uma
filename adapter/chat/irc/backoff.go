package irc

import "time"

// Backoff defaults of the retry inside Run: a receiver that loses its
// connection retries briefly before it returns a retryable error, and the
// engine's supervisor owns the reconnect policy from there.
const (
	// DefaultBackoffMin is the first delay.
	DefaultBackoffMin = time.Second
	// DefaultBackoffMax caps the delay.
	DefaultBackoffMax = 30 * time.Second
	// DefaultBackoffAttempts is how many connections in a row may fail
	// before Run returns.
	DefaultBackoffAttempts = 3
)

// Clock supplies the time source a Backoff sleeps against.
type Clock interface {
	// Now returns the current time.
	Now() time.Time
	// After returns a channel that receives after d elapses.
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// SystemClock is the default Clock.
var SystemClock Clock = realClock{}

// Backoff is an exponential retry schedule. A nil Clock falls back to
// SystemClock, so a Backoff built as a plain struct literal works.
type Backoff struct {
	// Min is the delay before the first retry.
	Min time.Duration
	// Max caps the delay however many attempts have elapsed.
	Max time.Duration
	// Attempts is how many retries are allowed before Done reports true;
	// zero or negative is unlimited.
	Attempts int
	// Clock is the time source; nil means SystemClock.
	Clock Clock
}

// NewBackoff returns the default schedule: 1s doubling to 30s, three
// attempts, system clock.
func NewBackoff() Backoff {
	return Backoff{Min: DefaultBackoffMin, Max: DefaultBackoffMax, Attempts: DefaultBackoffAttempts, Clock: SystemClock}
}

// Next returns the delay before retry n, counting from 1: it doubles from
// Min and is clamped to Max; n below 1 is 1. It holds no counter, so one
// Backoff can be shared by independent loops.
func (b Backoff) Next(n int) time.Duration {
	lo, hi := b.bounds()
	if n < 1 {
		n = 1
	}
	d := lo
	for i := 1; i < n; i++ {
		// Double with an overflow guard: a large n saturates at hi.
		if d > hi/2 {
			return hi
		}
		d *= 2
	}
	return min(d, hi)
}

// Done reports whether attempt n has exhausted the budget.
func (b Backoff) Done(n int) bool {
	return b.Attempts > 0 && n > b.Attempts
}

// Wait blocks for Next(n), or until done is closed; it reports false when
// done ended it early.
func (b Backoff) Wait(n int, done <-chan struct{}) bool {
	clock := b.Clock
	if clock == nil {
		clock = SystemClock
	}
	select {
	case <-clock.After(b.Next(n)):
		return true
	case <-done:
		return false
	}
}

// Schedule returns the first n delays.
func (b Backoff) Schedule(n int) []time.Duration {
	out := make([]time.Duration, 0, max(n, 0))
	for i := 1; i <= n; i++ {
		out = append(out, b.Next(i))
	}
	return out
}

// bounds resolves Min and Max, substituting defaults for unset or inverted
// values.
func (b Backoff) bounds() (lo, hi time.Duration) {
	lo, hi = b.Min, b.Max
	if lo <= 0 {
		lo = DefaultBackoffMin
	}
	if hi <= 0 {
		hi = DefaultBackoffMax
	}
	return lo, max(hi, lo)
}
