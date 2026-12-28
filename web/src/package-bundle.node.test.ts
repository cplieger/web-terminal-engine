import { describe, expect, it } from "vitest";
import { dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";

const src = dirname(fileURLToPath(import.meta.url));

/** The source files whose code reaches the bundle of a page that runs `code`. */
async function bundledFiles(code: string): Promise<string[]> {
  const { metafile } = await build({
    stdin: { contents: code, resolveDir: src, loader: "ts" },
    absWorkingDir: src,
    bundle: true,
    format: "esm",
    write: false,
    metafile: true,
    logLevel: "silent",
  });
  return Object.values(metafile.outputs).flatMap((o) =>
    Object.entries(o.inputs)
      .filter(([, i]) => i.bytesInOutput > 0)
      .map(([file]) => file),
  );
}

describe("package.json sideEffects", () => {
  it("leaves the renderer and the connection out of a page that only maps keys", async () => {
    const files = await bundledFiles(
      'import { keyboard } from "./index.ts"; globalThis.onkeydown = (e) => keyboard.mapKeyboardEvent(e);',
    );
    expect(files).toContain("keyboard.ts");
    expect(files).not.toContain("render.ts");
    expect(files).not.toContain("connection.ts");
  });
});
