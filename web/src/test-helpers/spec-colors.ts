// Display spec color derivations, authored from the published standards, never from
// the engine's wire.go, for the conformance tests to assert the engine against. The
// 256-color cube and grayscale ramp follow xterm's
// 256colres.pl (`man xterm`, ISO 6429 SGR 38;5); truecolor SGR 38;2 is the RGB
// triple. The 16 base colors are a palette choice, and this engine's documented
// choice is kitty's default palette (kitty16).

/**
 * cube256 returns the standard RGB for an xterm 256-color CUBE index (16-231).
 * The cube is 6×6×6: index i → n=i-16, (r,g,b) base-6 digits of n, each level
 * mapped 0→0 and k>0→55+40·k (so the six levels are 0,95,135,175,215,255).
 * Throws for out-of-range indices so a test can't silently pass on a bad index.
 */
function cube256(index: number): number {
  if (index < 16 || index > 231) {
    throw new RangeError(`cube256: index ${index} outside 16..231`);
  }
  const n = index - 16;
  const level = (k: number): number => (k === 0 ? 0 : 55 + 40 * k);
  const r = level(Math.floor(n / 36));
  const g = level(Math.floor(n / 6) % 6);
  const b = level(n % 6);
  return (r << 16) | (g << 8) | b;
}

/**
 * grayscale256 returns the standard RGB for an xterm 256-color GRAYSCALE index
 * (232-255): v = 8 + 10·(index-232), giving 24 grays from 8 to 238.
 */
function grayscale256(index: number): number {
  if (index < 232 || index > 255) {
    throw new RangeError(`grayscale256: index ${index} outside 232..255`);
  }
  const v = 8 + 10 * (index - 232);
  return (v << 16) | (v << 8) | v;
}

/**
 * standard256 returns the spec RGB for a 256-color index in the cube or
 * grayscale range (16-255). Indices 0-15 are terminal-defined (palette choice)
 * and intentionally NOT covered — call cube256/grayscale256 semantics via this
 * for 16-255 only.
 */
export function standard256(index: number): number {
  if (index >= 16 && index <= 231) {
    return cube256(index);
  }
  if (index >= 232 && index <= 255) {
    return grayscale256(index);
  }
  throw new RangeError(`standard256: index ${index} is terminal-defined (0-15) or invalid`);
}

/** rgb packs an (r,g,b) truecolor triple to 0xRRGGBB, the SGR direct-color value. */
export function rgb(r: number, g: number, b: number): number {
  return (r << 16) | (g << 8) | b;
}

/**
 * kitty16 is kitty's default palette (`color0`..`color15` in kitty's
 * `kitty/options/definition.py`), the RGB of SGR 30-37/90-97 (and 40-47/100-107):
 * 0-7 normal, 8-15 bright: the palette the engine documents as its default.
 */
export const kitty16: readonly number[] = [
  0x000000, // 0  black
  0xcc0403, // 1  red
  0x19cb00, // 2  green
  0xcecb00, // 3  yellow
  0x0d73cc, // 4  blue
  0xcb1ed1, // 5  magenta
  0x0dcdcd, // 6  cyan
  0xdddddd, // 7  white
  0x767676, // 8  bright black
  0xf2201f, // 9  bright red
  0x23fd00, // 10 bright green
  0xfffd00, // 11 bright yellow
  0x1a8fff, // 12 bright blue
  0xfd28ff, // 13 bright magenta
  0x14ffff, // 14 bright cyan
  0xffffff, // 15 bright white
];

/** hex formats a 0xRRGGBB value as the CSS "#rrggbb" hex notation. Local to this
 *  file: cssColor below is the only caller, and it is what the tiers compare
 *  against — a rendered span reports the CSSOM serialization, never the hex the
 *  renderer authored. */
function hex(value: number): string {
  return "#" + (value >>> 0).toString(16).padStart(6, "0");
}

/**
 * cssColor formats a 0xRRGGBB spec value as a browser serializes a style read back
 * (`rgb(r, g, b)`, CSS Color 4), since the renderer writes hex and CSSOM never
 * returns the authored text. Both sides go through the browser's serializer, so the
 * spec integer stays the authority and only a format difference is ignored.
 */
export function cssColor(value: number): string {
  const probe = document.createElement("span");
  probe.style.color = hex(value);
  return probe.style.color;
}
