import { defineConfig } from "tsup";

// ESM only. "use client" on the entry: every export is interactive.
// @ciphera-net/facet is a peer (HoldDialog draws Facet's Modal and Button), so
// the app's own copy is used and the dialog matches every other dialog.
export default defineConfig({
  entry: { index: "src/index.ts" },
  format: ["esm"],
  dts: true,
  sourcemap: true,
  clean: true,
  banner: { js: '"use client";' },
  external: ["react", "react-dom", "@ciphera-net/facet"],
});
