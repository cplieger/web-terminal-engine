// Two projects. The browser (a real headless Chromium) is the default, since it is
// where this package ships: real DOM, Canvas2D text metrics and layout. A file runs
// in Node only with the `.node.test.ts` suffix, and only for a Node capability: the
// wire-golden readers load fixtures by name, and wire-manifest writes a regenerated
// manifest under UPDATE_GOLDEN=1, which no Vite import can do. web/e2e/** is
// Playwright's (`npm run test:e2e`), so both projects glob under src/.
import { playwright } from "@vitest/browser-playwright";
import { defineConfig } from "vitest/config";

export default defineConfig({
  // The golden fixtures in ../render-golden/ sit above this Vite root, and browser
  // tests import them (?raw, ?url): Vite's dev-server file guard refuses a path
  // outside the root unless an allow entry covers it.
  server: {
    fs: {
      allow: [".", ".."],
    },
  },
  test: {
    projects: [
      // `extends: true` is required: without it a project inherits nothing from the
      // root `test` block, and a dropped strictness option never fails a test.
      {
        extends: true,
        test: {
          name: "node",
          environment: "node",
          include: ["src/**/*.node.test.ts"],
        },
      },
      {
        extends: true,
        test: {
          name: "browser",
          include: ["src/**/*.test.ts"],
          exclude: ["src/**/*.node.test.ts", "node_modules/**"],
          browser: {
            enabled: true,
            headless: true,
            provider: playwright({
              launchOptions: {
                // Chromium's new headless mode: the real browser, not headless-shell.
                channel: "chromium",
                // Chromium delivers animation frames at ~60Hz, so each frame a test awaits
                // costs it ~16.7ms; this removes the cap. Measured 1.70x on this suite.
                args: ["--disable-frame-rate-limit"],
              },
            }),
            instances: [{ browser: "chromium" }],
            // Fixed viewport so layout-dependent assertions are reproducible;
            // a real browser computes real boxes.
            viewport: { width: 1280, height: 720 },
            // A failure screenshot per failing test is noise in CI and cannot
            // be read from a job log; the assertion diff is the artifact.
            screenshotFailures: false,
          },
        },
      },
    ],
    // No `include` at this level: `extends: true` MERGES array options into
    // each project, so a root include glob would be appended to the node
    // project's and pull every browser test into it. Both projects declare
    // their own; collection is theirs alone.
    exclude: ["node_modules/**"],
    passWithNoTests: false,
    allowOnly: false,
    globals: false,
    expect: {
      requireAssertions: true,
    },
    clearMocks: true,
    mockReset: true,
    restoreMocks: true,
    unstubEnvs: true,
    unstubGlobals: true,
    bail: process.env["CI"] ? 1 : 0,
    testTimeout: 5000,
    hookTimeout: 10000,
    slowTestThreshold: 300,
    sequence: {
      shuffle: { files: false, tests: false },
      concurrent: false,
      hooks: "stack",
    },
    setupFiles: ["./src/fc-strict-setup.ts", "./src/engine-fixture-setup.ts"],
    printConsoleTrace: true,
    expandSnapshotDiff: true,
    coverage: {
      provider: "v8",
      include: ["src/**/*.ts"],
      exclude: ["src/**/*.test.ts", "src/**/*.d.ts", "src/**/*-setup.ts"],
      reportOnFailure: true,
      reporter: ["text", "text-summary", "lcov"],
    },
  },
});
