import { defineConfig } from "tsup";

// ESM only, with code splitting: `Avatar` loads the renderer (DiceBear and the
// ~300 KB Open Peeps definition) through a dynamic import, so a page that shows
// an avatar pays for it in a separate chunk, never in its first-load JS.
// "use client" lands on the component entry only — `render` is plain and safe on
// a server (an email, a static page).
//
// The Open Peeps definition is BUNDLED into our chunk (noExternal), not left as
// an import of `@dicebear/styles/open-peeps.json`: plain Node refuses a JSON
// import without `with { type: 'json' }` (ERR_IMPORT_ATTRIBUTE_MISSING), and
// esbuild drops that attribute on an external import. Bundled, every runtime —
// Node, webpack, Turbopack — loads the same module. @dicebear/core stays a
// normal (external, pinned) dependency.
export default defineConfig([
  {
    entry: { index: "src/index.ts" },
    format: ["esm"],
    splitting: true,
    dts: true,
    sourcemap: true,
    clean: true,
    banner: { js: '"use client";' },
    external: ["react", "react-dom"],
    loader: { ".json": "json" },
    noExternal: ["@dicebear/styles"],
  },
  {
    entry: { render: "src/render.ts" },
    format: ["esm"],
    dts: true,
    sourcemap: true,
    clean: false,
    loader: { ".json": "json" },
    noExternal: ["@dicebear/styles"],
  },
]);
