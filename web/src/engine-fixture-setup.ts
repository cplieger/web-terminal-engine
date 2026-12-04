import { afterEach } from "vitest";

import { disposeAllFixtures } from "./test-helpers/dispose-registry.js";
import { dropRetired } from "./touch-arbiter.js";

afterEach(() => {
  disposeAllFixtures();
  if (typeof document !== "undefined") {
    dropRetired(document);
  }
});
