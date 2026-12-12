// The supersede frame's index translation, which the server decides
// (terminal/supersede.go translateSuperseded) and the client applies to the
// line a reader holds. Both halves test against wire-golden/supersede-translate.json.

/**
 * The index of the row that now holds old index `x`'s first cell: linear
 * between two points, slope 1 past the last, and below the first point slope 1
 * down to `below`. With no points every index maps to `below`. `points` are
 * `[old, new]` pairs ascending in both.
 */
export function translateSuperseded(
  below: number,
  points: readonly (readonly [number, number])[],
  x: number,
): number {
  const first = points[0];
  if (first === undefined) {
    return below;
  }
  if (x < first[0]) {
    return Math.max(below, first[1] - (first[0] - x));
  }
  // Binary search for the last point at or below x: a map holds a point per
  // changed line of the whole history.
  let lo = 0;
  let hi = points.length - 1;
  while (lo < hi) {
    const mid = (lo + hi + 1) >> 1;
    const m = points[mid];
    if (m !== undefined && m[0] <= x) {
      lo = mid;
    } else {
      hi = mid - 1;
    }
  }
  const p = points[lo] ?? first;
  const next = points[lo + 1];
  const [o0, n0] = p;
  if (next === undefined) {
    return n0 + (x - o0);
  }
  const [o1, n1] = next;
  return n0 + Math.floor(((x - o0) * (n1 - n0)) / (o1 - o0));
}
