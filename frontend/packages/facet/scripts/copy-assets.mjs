// Copies the base stylesheet into dist/ so `@ciphera-net/facet/styles` resolves.
import { copyFileSync, mkdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const here = dirname(fileURLToPath(import.meta.url));
const src = join(here, "..", "src", "styles", "facet.css");
const dist = join(here, "..", "dist");
mkdirSync(dist, { recursive: true });
copyFileSync(src, join(dist, "facet.css"));
console.log("facet: copied facet.css -> dist/facet.css");
