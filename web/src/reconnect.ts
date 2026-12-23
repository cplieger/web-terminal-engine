// Reconnect delay: exponential backoff capped at MAX_DELAY_MS, plus uniform jitter
// in [0, JITTER_MS) per attempt, so tabs that lose the network together do not
// reconnect together. A caller can pass a deterministic random() (default
// Math.random).

/** Initial backoff delay in milliseconds. Used by the first retry after a clean connection. */
export const INITIAL_DELAY_MS = 500;

/** Maximum (capped) base delay in milliseconds. */
export const MAX_DELAY_MS = 8000;

/** Maximum jitter added per attempt (uniform random, exclusive upper bound). */
export const JITTER_MS = 250;

/** Result of computing the next backoff step. */
interface BackoffStep {
  /** Milliseconds to wait before the next reconnect attempt. */
  scheduledMs: number;
  /** New base delay to feed into the subsequent call. */
  nextBaseMs: number;
}

/**
 * nextBackoffDelay returns this attempt's wait (currentBaseMs + r * JITTER_MS) and
 * the next base (min(currentBaseMs * 2, MAX_DELAY_MS)) for a finite, non-negative
 * currentBaseMs. r is random() clamped into [0, 1), a non-finite sample read as 0.
 */
export function nextBackoffDelay(
  currentBaseMs: number,
  random: () => number = Math.random,
): BackoffStep {
  const r = clamp01(random());
  const scheduledMs = currentBaseMs + r * JITTER_MS;
  const nextBaseMs = Math.min(currentBaseMs * 2, MAX_DELAY_MS);
  return { scheduledMs, nextBaseMs };
}

function clamp01(x: number): number {
  if (!Number.isFinite(x) || x < 0) {
    return 0;
  }
  if (x >= 1) {
    return 0.999_999_999;
  }
  return x;
}
