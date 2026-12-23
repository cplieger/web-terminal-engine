// Renders web/wire-compatibility.json, the language-neutral wire revision and floor,
// from WIRE_COMPATIBILITY, so the TypeScript half stays the one source. The file is
// checked in (wire-manifest.node.test.ts guards drift) because npm and JSR publish
// the working tree with no build step. It carries no package version: publish sets
// that after checkout, so an embedded one would stay the 0.1.0 placeholder.
// web/README.md "Wire compatibility manifest" owns the public contract.

import { WIRE_COMPATIBILITY, type WireCompatibility } from "../wire-compatibility.js";

/**
 * Schema revision of the manifest FILE, independent of the wire protocol
 * revision it reports. A consumer must reject a `schemaVersion` it does not
 * understand rather than guess at the shape. Bumped only for a breaking
 * change to the manifest's own layout (a removed or repurposed field).
 */
export const WIRE_MANIFEST_SCHEMA_VERSION = 1;

/** Path of the checked-in artifact this module renders, relative to `web/`. */
export const WIRE_MANIFEST_PATH = "wire-compatibility.json";

/** Shape of the generated wire-compatibility manifest. */
interface WireManifest {
  /** Schema revision of this file's layout (see WIRE_MANIFEST_SCHEMA_VERSION). */
  readonly schemaVersion: number;
  /** Informational provenance note; not part of the parsed contract. */
  readonly generatedBy: string;
  /** The same values the TypeScript `WIRE_COMPATIBILITY` export carries. */
  readonly wireCompatibility: WireCompatibility;
}

/**
 * Builds the manifest object from the live TypeScript constants. Nesting the
 * protocol values under `wireCompatibility` keeps file-level metadata
 * (`schemaVersion`) in a separate namespace from the payload, so a future
 * metadata field can never collide with a protocol field name.
 */
export function buildWireManifest(): WireManifest {
  return {
    schemaVersion: WIRE_MANIFEST_SCHEMA_VERSION,
    generatedBy: "web/src/test-helpers/wire-manifest.ts",
    wireCompatibility: {
      protocolVersion: WIRE_COMPATIBILITY.protocolVersion,
      minimumServerProtocolVersion: WIRE_COMPATIBILITY.minimumServerProtocolVersion,
      incompatibleCloseCode: WIRE_COMPATIBILITY.incompatibleCloseCode,
    },
  };
}

/**
 * Renders the exact bytes of the checked-in manifest: two-space indentation and
 * a trailing newline, which is what `prettier --check` requires of a JSON file
 * in this repo. Comparing rendered text (not parsed objects) is what makes the
 * drift guard able to fail on a hand edit that happens to parse the same.
 */
export function renderWireManifest(): string {
  return `${JSON.stringify(buildWireManifest(), null, 2)}\n`;
}
