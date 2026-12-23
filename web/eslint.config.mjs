// The shared ruleset is ./eslint.config.base.mjs, synced from cplieger/ci;
// this file adds the end-to-end harness's deltas.
import baseConfig from "./eslint.config.base.mjs";

// The @cplieger/ui preset blocks the synced base adds do not apply to this
// package's client, so they are dropped here.
const base = baseConfig.filter((c) => c.name !== "cplieger/ui-recommended");

// The harness sits outside the tsconfig.json the project service discovers, so
// it joins allowDefaultProject on the base's own entry: with a later entry naming
// projectService, typescript-eslint 8 reports every tsconfig file "not found by
// the project service".
const withHarness = (config) => {
  const projectService = config.languageOptions?.parserOptions?.projectService;
  if (!projectService) {
    return config;
  }
  const allowDefaultProject = [...projectService.allowDefaultProject, "e2e/e2e-harness.ts"];
  return {
    ...config,
    languageOptions: {
      ...config.languageOptions,
      parserOptions: {
        ...config.languageOptions.parserOptions,
        projectService: { ...projectService, allowDefaultProject },
      },
    },
  };
};

export default [
  ...base.map(withHarness),
  { ignores: ["e2e/render-bench.mjs"] },
  {
    files: ["e2e/**/*.ts"],
    rules: {
      "@typescript-eslint/consistent-type-imports": [
        "error",
        { prefer: "type-imports", fixStyle: "inline-type-imports", disallowTypeAnnotations: false },
      ],
    },
  },
];
