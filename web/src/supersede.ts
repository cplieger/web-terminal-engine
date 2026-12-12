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
  let p = first;
  let next = points[1];
  for (let i = 2; next !== undefined && next[0] <= x; i++) {
    p = next;
    next = points[i];
  }
  const [o0, n0] = p;
  if (next === undefined) {
    return n0 + (x - o0);
  }
  const [o1, n1] = next;
  return n0 + Math.floor(((x - o0) * (n1 - n0)) / (o1 - o0));
}
