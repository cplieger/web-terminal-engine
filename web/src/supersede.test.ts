// The client's supersede translation, pinned to
// ../../wire-golden/supersede-translate.json, the hand-worked table
// terminal/supersede_test.go pins the server's translateSuperseded to.
import { describe, it, expect } from "vitest";
import { translateSuperseded } from "./supersede.js";
import tableRaw from "../../wire-golden/supersede-translate.json?raw";

interface Row {
  name: string;
  below: number;
  points: [number, number][];
  x: number;
  want: number;
}

const rows = JSON.parse(tableRaw) as Row[];

describe("the supersede translation shared with the server", () => {
  it("reads a non-empty table", () => {
    expect(rows.length).toBeGreaterThan(0);
  });

  it.each(rows)("$name", (r) => {
    expect(translateSuperseded(r.below, r.points, r.x)).toBe(r.want);
  });
});
