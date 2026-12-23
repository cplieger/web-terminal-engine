// Stryker's vitest config (stryker.config.json): vitest.config.ts without
// wire-golden.node.test.ts, which only plain runs (vitest.config.ts) cover.
import { defineConfig, mergeConfig } from "vitest/config";
import base from "./vitest.config.js";

export default mergeConfig(
  base,
  defineConfig({
    test: {
      exclude: ["node_modules/**", "src/wire-golden.node.test.ts"],
    },
  }),
);
