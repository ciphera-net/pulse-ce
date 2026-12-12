// Emits dist/facet-tokens.css from the compiled token serializer.
import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import { toCssVariables } from "../dist/index.js";

const here = dirname(fileURLToPath(import.meta.url));
const out = join(here, "..", "dist", "facet-tokens.css");
writeFileSync(out, toCssVariables(), "utf8");
console.log(`facet-tokens: wrote ${out}`);
