import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import type { KnownEndReason } from "./status-stream.js";

// error-codes.json is the table the package ships; the Go tests pin it to the
// server (terminal/error_codes_golden_test.go). This side pins KnownEndReason
// to it, so the TypeScript union and the shipped list name the same codes.
const ALL_END_REASONS = {
  start_failed: true,
  input_overflow: true,
} as const satisfies Record<KnownEndReason, true>;

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const table = JSON.parse(readFileSync(join(root, "error-codes.json"), "utf8")) as {
  endReasons: string[];
};

describe("error-codes.json", () => {
  it("lists exactly the KnownEndReason codes", () => {
    expect([...table.endReasons].sort()).toEqual(Object.keys(ALL_END_REASONS).sort());
  });
});
