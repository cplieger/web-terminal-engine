/**
 * A supersede (11) frame laid out per docs/wire-protocol.md: header, [8B]
 * below, [1B] flags (bit 0 complete), [4B] point count, then each point as two
 * uvarints, its old and new index less the previous point's.
 */
export function supersedeFrame(
  below: number,
  points: readonly (readonly [number, number])[],
  opts: { complete?: boolean; ack?: number } = {},
): ArrayBuffer {
  const bytes: number[] = [11];
  const u64 = (v: number): void => {
    const b = new DataView(new ArrayBuffer(8));
    b.setBigUint64(0, BigInt(v), true);
    bytes.push(...new Uint8Array(b.buffer));
  };
  const uvarint = (v: number): void => {
    let rest = v;
    while (rest >= 0x80) {
      bytes.push((rest % 0x80) | 0x80);
      rest = Math.floor(rest / 0x80);
    }
    bytes.push(rest);
  };
  u64(opts.ack ?? 0);
  u64(below);
  bytes.push(opts.complete === true ? 1 : 0);
  const n = points.length;
  bytes.push(n & 0xff, (n >>> 8) & 0xff, (n >>> 16) & 0xff, (n >>> 24) & 0xff);
  let prevOld = 0;
  let prevNew = 0;
  for (const [o, nw] of points) {
    uvarint(o - prevOld);
    uvarint(nw - prevNew);
    prevOld = o;
    prevNew = nw;
  }
  return new Uint8Array(bytes).buffer;
}
