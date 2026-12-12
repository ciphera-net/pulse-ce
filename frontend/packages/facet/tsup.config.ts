import { rmSync } from "node:fs";
import { defineConfig, type Options } from "tsup";

// The two builds below write into the same dist/ in parallel, so neither may
// clean it — clear it once, here, before either starts.
rmSync("dist", { recursive: true, force: true });

// The whole package is a client component library — RSC consumers import it
// inside client boundaries. A banner is simpler than per-file directives and
// survives bundling (esbuild otherwise strips inline "use client"). It lands on
// every emitted file, entries and shared chunks alike.
const shared: Options = {
  sourcemap: true,
  banner: { js: '"use client";' },
  // tsup already leaves every `dependencies`/`peerDependencies` entry external;
  // react/react-dom are listed for clarity.
  external: ["react", "react-dom"],
  clean: false,
};

export default defineConfig([
  // ESM: one output module per source module, so a consumer's bundler can drop
  // every component it never imports (package.json "sideEffects" marks the JS
  // as side-effect free). dist/index.js stays the single public entry and
  // re-exports exactly the same names as before.
  {
    ...shared,
    entry: [
      "src/**/*.{ts,tsx}",
      "!src/**/*.test.{ts,tsx}",
      // editor-only reference copy of the inlined worker; never imported
      "!src/utils/pow-worker.ts",
    ],
    format: ["esm"],
    splitting: true,
    dts: { entry: { index: "src/index.ts" } },
  },
  // CJS: unchanged — a single file for `require` consumers.
  {
    ...shared,
    entry: ["src/index.ts"],
    format: ["cjs"],
    splitting: false,
    dts: { entry: { index: "src/index.ts" } },
  },
]);
