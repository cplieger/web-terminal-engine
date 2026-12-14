package terminal

import "time"

// tokenBucket is one per-socket throttle. The socket's serial read loop owns
// it, so it takes no lock. Its zero value is full: the first take tops it up
// to the burst.
type tokenBucket struct {
	last   time.Time
	tokens float64
}

// take spends one token, first crediting one per refill elapsed since the
// last take, capped at burst. It reports false when the bucket is empty.
func (b *tokenBucket) take(burst float64, refill time.Duration) bool {
	now := time.Now()
	if !b.last.IsZero() {
		b.tokens += now.Sub(b.last).Seconds() / refill.Seconds()
	} else {
		b.tokens = burst
	}
	if b.tokens > burst {
		b.tokens = burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
