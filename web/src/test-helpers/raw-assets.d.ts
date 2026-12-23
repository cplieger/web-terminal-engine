// Types for the two Vite import suffixes the conformance suites use to reach the
// Go-generated goldens in ../../render-golden/, outside this npm package, so the
// tests run in the browser. Declared here, not through "vite/client" in
// tsconfig.test.json: vite is only a transitive dependency. Only the suffixes in
// use are declared, so a mistyped `?inline` fails to compile. test-helpers/ is
// outside package.json `files`, so these ambient modules never reach a consumer.

/** `?raw` yields the file's contents as a UTF-8 string. */
declare module "*?raw" {
  const content: string;
  export default content;
}

/** `?url` yields a URL the browser can fetch, which is how a BINARY golden is
 *  read without a lossy string round-trip. */
declare module "*?url" {
  const url: string;
  export default url;
}
