// Synced from cplieger/ci/configs/eslint.config.base.mjs. Change it there.
// Strict typed-linting config.
// References:
//   https://typescript-eslint.io/users/configs/#strict-type-checked
//   https://typescript-eslint.io/users/configs/#stylistic-type-checked
//   https://typescript-eslint.io/getting-started/typed-linting

import { readFileSync } from "node:fs";
import { join } from "node:path";

import js from "@eslint/js";
import tseslint from "typescript-eslint";

// A project whose package.json lists @cplieger/ui runs ui's design-language
// rules, resolved from its own node_modules so they follow its ui pin. A
// listed ui whose preset does not load fails the lint run; it never skips.
// Every block added is named UI_PRESET: an exempt repo drops them with
// `base.filter((c) => c.name !== "cplieger/ui-recommended")`, and an app that
// needs a narrower scope maps them to its own `files` and `ignores`.
const UI_PACKAGE = "@cplieger/ui";
const UI_PRESET = "cplieger/ui-recommended";

function listsUi() {
  let manifest;
  try {
    manifest = JSON.parse(readFileSync(join(import.meta.dirname, "package.json"), "utf8"));
  } catch (err) {
    if (err.code === "ENOENT") {
      return false;
    }
    throw err;
  }
  return ["dependencies", "devDependencies", "peerDependencies"].some(
    (key) => manifest[key]?.[UI_PACKAGE] !== undefined,
  );
}

async function uiPreset() {
  if (!listsUi()) {
    return [];
  }
  let plugin;
  try {
    // Built at run time: knip reads a literal specifier as a dependency even
    // where listsUi() skips this import, and fails a project without ui.
    plugin = (await import(`${UI_PACKAGE}/eslint`)).default;
  } catch (err) {
    throw new Error(
      `package.json lists @cplieger/ui, but @cplieger/ui/eslint did not load (${err.message}); run npm ci, or move ui to a version that ships it`,
      { cause: err },
    );
  }
  return [{ ...plugin.configs.recommended, name: UI_PRESET, files: ["**/*.{ts,tsx,mts,cts}"] }];
}

export default [
  // 1. Ignore generated/build outputs and configs that don't need linting.
  {
    ignores: [
      // Dependencies, at any depth
      "**/node_modules/**",
      // Build output / generated bundles (TS->JS, CSS bundles, etc.)
      "**/static/**",
      "**/static-src/dist/**",
      "**/dist/**",
      "**/build/**",
      "**/.next/**",
      "**/.cache/**",
      "**/coverage/**",
      // Minified / generated source
      "**/*.min.*",
      "**/*.gen.ts",
      "**/*.gen.js",
      "**/wire/*.gen.ts",
      // Test fixtures that aren't real code, including fixture trees that are
      // dead or unreachable by construction (a dead-code analyzer's inputs)
      "**/test-stubs/**",
      "**/__mocks__/**",
      "**/fixtures/**",
    ],
  },
  // 2. Strictest official preset combination (typed linting required).
  js.configs.recommended,
  ...tseslint.configs.strictTypeChecked,
  ...tseslint.configs.stylisticTypeChecked,

  // 3. Project setup — projectService auto-discovers tsconfig per file.
  {
    languageOptions: {
      ecmaVersion: 2024,
      sourceType: "module",
      parserOptions: {
        projectService: {
          // "*.mjs" covers THIS file, synced beside each consumer's
          // eslint.config.mjs as `eslint.config.base.mjs`, which the
          // "*.config.mjs" glob below does not match: without it the lint run
          // fails with "was not found by the project service" on this file.
          allowDefaultProject: ["*.mjs", "*.test.ts", "*.property.test.ts"],
          maximumDefaultProjectFileMatchCount_THIS_WILL_SLOW_DOWN_LINTING: 20,
        },
        tsconfigRootDir: import.meta.dirname,
      },
      globals: {
        // Browser
        window: "readonly",
        document: "readonly",
        navigator: "readonly",
        console: "readonly",
        fetch: "readonly",
        URL: "readonly",
        URLSearchParams: "readonly",
        setTimeout: "readonly",
        clearTimeout: "readonly",
        setInterval: "readonly",
        clearInterval: "readonly",
        requestAnimationFrame: "readonly",
        cancelAnimationFrame: "readonly",
        queueMicrotask: "readonly",
        WebSocket: "readonly",
        EventSource: "readonly",
        AbortController: "readonly",
        Headers: "readonly",
        Request: "readonly",
        Response: "readonly",
        FormData: "readonly",
        Blob: "readonly",
        File: "readonly",
        FileReader: "readonly",
        IntersectionObserver: "readonly",
        MutationObserver: "readonly",
        ResizeObserver: "readonly",
        CustomEvent: "readonly",
        Event: "readonly",
        EventTarget: "readonly",
        TextEncoder: "readonly",
        TextDecoder: "readonly",
        crypto: "readonly",
        btoa: "readonly",
        atob: "readonly",
        // Service Worker
        self: "readonly",
        ServiceWorkerGlobalScope: "readonly",
        clients: "readonly",
        // Test runner globals (vitest auto-injected)
        describe: "readonly",
        it: "readonly",
        test: "readonly",
        expect: "readonly",
        beforeAll: "readonly",
        beforeEach: "readonly",
        afterAll: "readonly",
        afterEach: "readonly",
        vi: "readonly",
      },
    },
    rules: {
      // Allow `_`-prefixed unused names.
      "@typescript-eslint/no-unused-vars": [
        "error",
        {
          argsIgnorePattern: "^_",
          varsIgnorePattern: "^_",
          caughtErrorsIgnorePattern: "^_",
          destructuredArrayIgnorePattern: "^_",
          ignoreRestSiblings: true,
        },
      ],
      // Enforce `import type {...}` for types.
      "@typescript-eslint/consistent-type-imports": [
        "error",
        { prefer: "type-imports", fixStyle: "inline-type-imports" },
      ],
      // JSR wants the type written on every exported name, also where the value
      // says it already ("missing-explicit-type"); this rule refuses it there.
      "@typescript-eslint/no-unnecessary-type-annotations": "off",
      // Discourage `any`, prefer `unknown`.
      "@typescript-eslint/no-explicit-any": "error",
      // Avoid silent fall-through bugs in async event handlers.
      "@typescript-eslint/no-misused-promises": [
        "error",
        { checksVoidReturn: { attributes: false } },
      ],
      // Prefer literal numeric/string template parts (catches accidental coercion).
      "@typescript-eslint/restrict-template-expressions": [
        "error",
        { allowNumber: true, allowBoolean: true, allowNullish: false },
      ],
      "@typescript-eslint/switch-exhaustiveness-check": [
        "error",
        { considerDefaultExhaustiveForUnions: true },
      ],
      // Console policy.
      "no-console": ["warn", { allow: ["warn", "error"] }],
      // Equality: enforce strict ===.
      eqeqeq: ["error", "always", { null: "ignore" }],
      curly: ["error", "all"],
      "no-var": "error",
      "prefer-const": "error",
      "no-throw-literal": "error",
    },
  },

  // 4. Tests: typed but with relaxed rules (tests deliberately break invariants).
  {
    files: [
      "**/*.test.ts",
      "**/*.fuzz.test.ts",
      "**/*.property.test.ts",
      "**/test-helpers/**",
      "**/__mocks__/**",
    ],
    rules: {
      "@typescript-eslint/no-non-null-assertion": "off",
      "@typescript-eslint/no-explicit-any": "off",
      "@typescript-eslint/no-unsafe-assignment": "off",
      "@typescript-eslint/no-unsafe-member-access": "off",
      "@typescript-eslint/no-unsafe-call": "off",
      "@typescript-eslint/no-unsafe-argument": "off",
      "@typescript-eslint/no-unsafe-return": "off",
      "@typescript-eslint/no-extraneous-class": "off",
      "@typescript-eslint/no-unnecessary-condition": "off",
      "@typescript-eslint/no-misused-spread": "off",
      "@typescript-eslint/unbound-method": "off",
      "@typescript-eslint/require-await": "off",
      "no-console": "off",
    },
  },

  // 5. Generated and config files + tests: drop type-checked rules.
  {
    files: [
      "**/*.gen.ts",
      "**/wire/*.ts",
      "vitest.config.ts",
      "*.config.ts",
      "*.config.mjs",
      // This file; see the allowDefaultProject note above.
      "*.mjs",
      "*.config.js",
      "**/*.test.ts",
      "**/*.fuzz.test.ts",
      "**/*.property.test.ts",
      "test-stubs/**",
    ],
    ...tseslint.configs.disableTypeChecked,
  },

  // 6. @cplieger/ui's design-language rules; see UI_PRESET above.
  ...(await uiPreset()),
];
