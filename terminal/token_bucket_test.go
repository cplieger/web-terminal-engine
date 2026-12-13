//go:build unix

package terminal

import (
	"testing"
	"testing/synctest"
	"time"
)

// TestTokenBucket pins the shared bucket's arithmetic beyond what each socket
// bucket's own test covers: a partial refill credits a fraction, and a
// socket's buckets do not share a fill.
func TestTokenBucket(t *testing.T) {
	t.Run("half a refill period credits no whole token", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := tokenBucket{last: time.Now()}
			time.Sleep(time.Second)
			if b.take(4, 2*time.Second) {
				t.Fatal("token granted after half a refill period from empty")
			}
			time.Sleep(time.Second)
			if !b.take(4, 2*time.Second) {
				t.Error("token refused once the two halves add up to one refill period")
			}
		})
	})

	t.Run("a socket's buckets keep separate fills", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st := &clientState{}
			for range int(historyBurst) {
				st.history.take(historyBurst, historyRefill)
			}
			if !st.resume.take(resumeBurst, resumeRefillEvery) {
				t.Error("resume refused after the history bucket emptied")
			}
			if !st.ephemeral.take(ephemeralBurst, ephemeralRefill) {
				t.Error("ephemeral input refused after the history bucket emptied")
			}
		})
	})
}
