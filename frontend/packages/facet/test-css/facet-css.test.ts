import { describe, it, expect } from "vitest";
import { readFileSync, readdirSync, statSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const here = dirname(fileURLToPath(import.meta.url));
const css = readFileSync(join(here, "..", "src", "styles", "facet.css"), "utf8");

describe("facet.css base layer", () => {
  it("defines the shadcn :root tokens as RGB triplets (dark palette)", () => {
    expect(css).toContain("--background: 10 10 10;");
    expect(css).toContain("--foreground: 244 244 244;");
    expect(css).toContain("--card: 15 15 15;");
    expect(css).toContain("--primary: 253 94 15;");
    expect(css).toContain("--primary-foreground: 10 10 10;");
    expect(css).toContain("--muted-foreground: 138 138 138;");
    expect(css).toContain("--border: 28 28 28;");
    expect(css).toContain("--input: 36 36 36;");
    expect(css).toContain("--ring: 253 94 15;");
    expect(css).toContain("--destructive: 248 131 107;");
  });

  it("is sharp, dark by default, and has no .dark override block", () => {
    expect(css).toContain("--radius: 0px;");
    // Dark is the bare :root. A `.dark` block would make dark depend on a class
    // and break every consumer that never sets one.
    expect(css).not.toMatch(/\.dark\s*\{/);
    expect(css).not.toContain("backdrop-blur");
  });

  it("wires the Facet font stack via CSS variables with fallbacks", () => {
    expect(css).toContain("--font-sans:");
    expect(css).toContain("Geist");
    expect(css).not.toContain("Space Grotesk");
    expect(css).toContain("JetBrains Mono");
  });

  it("applies the display slot to headings (h1/h2) with weight emphasis", () => {
    expect(css).toMatch(/h1,\s*h2\s*\{[^}]*font-family:\s*var\(--font-display\)/);
    expect(css).toMatch(/h1,\s*h2\s*\{[^}]*font-weight:\s*600/);
    // body must stay on the sans stack
    expect(css).toMatch(/body\s*\{[^}]*font-family:\s*var\(--font-sans\)/);
  });
});

// ── Light palette (Pulse design 23-09-2026, D4 "Canvas" + D7 "Match system") ──

/** Declarations of the first rule whose selector matches, as { --var: value }. */
function block(source: string, selector: RegExp): Record<string, string> {
  const m = source.match(new RegExp(selector.source + "\\s*\\{([^}]*)\\}", selector.flags));
  if (!m) throw new Error(`no block for ${selector}`);
  const out: Record<string, string> = {};
  for (const [, k, v] of m[1].matchAll(/(--[a-z-]+):\s*([^;]+);/g)) out[k] = v.trim();
  return out;
}
const dark = block(css, /^:root/m);
const light = block(css, /:root\.light/);
const media = css.match(/@media \(prefers-color-scheme: light\)\s*\{([\s\S]*?)\n\}/);
const system = block(media ? media[1] : "", /:root\.theme-system/);

// Variables that are not colour and must NOT be themed.
const NOT_COLOUR = /^--(radius|ease-apple|font-)/;
const colourVars = Object.keys(dark).filter((k) => !NOT_COLOUR.test(k));

function rgb(v: string): [number, number, number] {
  const t = v.split(/\s+/).map(Number);
  if (t.length !== 3 || t.some(Number.isNaN)) throw new Error(`not an RGB triplet: ${v}`);
  return t as [number, number, number];
}
function contrast(a: [number, number, number], b: [number, number, number]): number {
  const lum = (c: [number, number, number]) =>
    c.map((x) => { const s = x / 255; return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4; })
     .reduce((acc, x, i) => acc + x * [0.2126, 0.7152, 0.0722][i], 0);
  const [hi, lo] = [lum(a), lum(b)].sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
}

describe("facet.css light palette", () => {
  it("the light class and the match-system media block are identical", () => {
    expect(Object.keys(light).length).toBeGreaterThan(0);
    expect(system).toEqual(light);
  });

  it("themes every colour variable the dark palette declares, and nothing else", () => {
    expect(Object.keys(light).sort()).toEqual(colourVars.sort());
  });

  it("leaves the dark palette unchanged for consumers that never opt in", () => {
    expect(dark["--background"]).toBe("10 10 10");
    expect(dark["--brand-ink"]).toBe("253 94 15");
    expect(dark["--scrollbar-thumb"]).toBe("rgba(255, 255, 255, 0.08)");
    expect(dark["--selection-fg"]).toBe("#fff");
  });

  it("keeps the brand fill in light; only orange as text changes", () => {
    expect(light["--primary"]).toBe(dark["--primary"]);
    expect(light["--ring"]).toBe(dark["--ring"]);
    expect(light["--brand-ink"]).not.toBe(dark["--brand-ink"]);
  });

  // [text, surface] pairs a reader actually meets. Each must be >= 4.5:1 (WCAG AA).
  const PAIRS: Array<[string, string]> = [
    ["--foreground", "--background"], ["--foreground", "--card"], ["--foreground", "--muted"],
    ["--muted-foreground", "--background"], ["--muted-foreground", "--card"], ["--muted-foreground", "--muted"],
    ["--brand-ink", "--background"], ["--brand-ink", "--card"],
    ["--destructive", "--card"], ["--destructive", "--background"],
    ["--primary-foreground", "--primary"], ["--destructive-foreground", "--destructive"],
    ["--accent-foreground", "--accent"], ["--secondary-foreground", "--secondary"],
  ];
  for (const [fg, bg] of PAIRS) {
    it(`light ${fg} on ${bg} is at least 4.5:1`, () => {
      expect(contrast(rgb(light[fg]), rgb(light[bg]))).toBeGreaterThanOrEqual(4.5);
    });
  }

  it("draws the scrollbar and selection from variables, not raw white", () => {
    const outsideRoots = css.replace(/:root[^{]*\{[^}]*\}/g, "");
    expect(outsideRoots).not.toMatch(/rgba\(255, 255, 255/);
    expect(css).toMatch(/::selection\s*\{[^}]*color:\s*var\(--selection-fg\)/);
  });
});

// ── A pop-up's surface (0.25.7 glass; solid, without a blur, since 0.25.10) ──

/** The declarations of the rule whose selector list is exactly `selector`. */
function rule(selector: string): string {
  const esc = selector.replace(/[.*+?^${}()|[\]\\:]/g, "\\$&").replace(/,\s*/g, ",\\s*");
  // The selector list must open the rule: after a closing brace or a comment,
  // never the tail of a longer list.
  const m = css.match(new RegExp(`(\\}|\\*\\/)\\s*${esc}\\s*\\{([^}]*)\\}`));
  if (!m) throw new Error(`no rule for ${selector}`);
  return m[2];
}

describe("facet.css glass", () => {
  it("draws a pop-up's fill solid, in the theme's popover colour", () => {
    // Solid since 0.25.10: a see-through fill would show the page through it, and the blur that hid
    // that flickered on macOS in Low Power Mode.
    const body = rule(".facet-glass,\n.facet-glass-layer::before");
    expect(body).toContain("background-color: rgb(var(--popover));");
    expect(body).not.toContain("backdrop-filter");
  });

  it("draws no live blur anywhere in the sheet (0.25.10)", () => {
    // A backdrop filter flickers on macOS in Low Power Mode, where the page's movement starts and
    // stops; a headless browser never shows it, so this is what holds the rule. `none` switches one
    // off and passes. Comments may name it.
    const code = css.replace(/\/\*[\s\S]*?\*\//g, " ");
    expect(code).not.toMatch(/backdrop-filter\s*:(?!\s*none\b)/);
    // Control: the pattern catches the 0.25.9 declaration and passes one switched off.
    expect("a { -webkit-backdrop-filter: blur(40px) saturate(1.5); }").toMatch(/backdrop-filter\s*:(?!\s*none\b)/);
    expect("a { backdrop-filter: none; }").not.toMatch(/backdrop-filter\s*:(?!\s*none\b)/);
  });

  it("keeps the backdrop filter OFF a surface that holds the app's content", () => {
    // A backdrop filter on the surface would make it the containing block of
    // every fixed descendant (a fixed Select list inside a Modal).
    const own = css
      .split(/\n(?=[.:@\/a-z*\[])/)
      .filter((chunk) => /^\.facet-glass-layer(\s*,|\s*\{)/.test(chunk) || /,\s*\.facet-glass-layer\s*[,{]/.test(chunk))
      .join("\n");
    expect(own).not.toContain("backdrop-filter");
    expect(rule(".facet-glass-layer")).toContain("background-color: transparent;");
    const before = rule(".facet-glass-layer::before");
    expect(before).toContain('content: "";');
    expect(before).toContain("position: absolute;");
    expect(before).toContain("inset: 0;");
    expect(before).toContain("z-index: -1;");
    expect(before).toContain("pointer-events: none;");
  });

  it("gives every pop-up the ink's hairline and a light shadow, never Facet's old heavy one", () => {
    expect(rule(".facet-glass,\n.facet-glass-layer")).toContain("border-color: rgb(var(--glass-ink) / 0.08);");
    const shadow = rule(".facet-glass,\n.facet-glass-layer,\n.facet-glass-dark");
    expect(shadow).toContain("box-shadow: 0 10px 15px -3px rgb(0 0 0 / 0.1), 0 4px 6px -4px rgb(0 0 0 / 0.1);");
  });

  it("keeps the tooltip and the info pop-up dark in every theme, solid", () => {
    const body = rule(".facet-glass-dark");
    expect(body).toContain("background-color: rgb(15 15 15);");
    expect(body).toContain("border-color: rgb(255 255 255 / 0.08);");
    expect(body).not.toContain("backdrop-filter");
  });

  it("themes the hairline, and keeps --glass-popover at 1 in every theme for apps that read it", () => {
    expect(dark["--glass-popover"]).toBe("1");
    expect(dark["--glass-ink"]).toBe("255 255 255");
    expect(light["--glass-popover"]).toBe("1");
    expect(light["--glass-ink"]).toBe("10 10 10");
  });
});

describe("Facet's pop-ups take the shared surface, and no component draws a blur", () => {
  // The old floating recipe (an opaque popover or card fill with a heavy shadow)
  // must not come back on any surface: every pop-up takes a facet-glass class.
  const dir = join(here, "..", "src", "components");
  const files = [
    "Tooltip.tsx", "InfoTip.tsx", "Select.tsx", "UserMenu.tsx", "AppLauncher.tsx", "Toast.tsx",
    "SessionExpiryWarning.tsx", "Modal.tsx", "settings/SettingsModal.tsx", "settings/ProfileSettings.tsx",
    "shell/EntityPicker.tsx", "shell/AppShell.tsx", "shell/CommandPalette.tsx",
  ];
  for (const f of files) {
    it(`${f} uses a glass class and no opaque pop-up recipe`, () => {
      const src = readFileSync(join(dir, f), "utf8");
      expect(src).toMatch(/facet-glass(-layer|-dark)?\b/);
      expect(src).not.toMatch(/\bshadow-(lg|xl|2xl)\b/);
      expect(src).not.toMatch(/\bbg-popover\b/);
    });
  }

  it("no component draws a live blur (0.25.10)", () => {
    // Every surface is solid: a Tailwind backdrop utility, a backdrop-filter in a style string or a
    // backdropFilter style would bring back the flicker on macOS in Low Power Mode. Tests and
    // comments may name them.
    const LIVE_BLUR =
      /\bbackdrop-(?:blur|saturate|brightness|contrast|grayscale|hue-rotate|invert|opacity|sepia)\b|backdrop-filter\s*:(?!\s*none\b)|[bB]ackdropFilter\s*:(?!\s*['"`]none['"`])/;
    const strip = (src: string) => src.replace(/\/\*[\s\S]*?\*\//g, " ").replace(/(^|[^:'"`\\])\/\/[^\n]*/gm, "$1");
    // Control: the pattern catches each form and passes a filter switched off.
    for (const bad of ['"bg-black/70 backdrop-blur"', "';backdrop-filter:blur(4px)'", "{ backdropFilter: 'blur(8px)' }"]) {
      expect(strip(bad)).toMatch(LIVE_BLUR);
    }
    expect(strip("{ backdropFilter: 'none' } // backdrop-blur")).not.toMatch(LIVE_BLUR);
    const found: string[] = [];
    const walk = (d: string) => {
      for (const name of readdirSync(d)) {
        const path = join(d, name);
        if (statSync(path).isDirectory()) walk(path);
        else if (/\.(tsx?|css)$/.test(name) && !/\.test\.tsx?$/.test(name) && LIVE_BLUR.test(strip(readFileSync(path, "utf8")))) {
          found.push(path.slice(path.indexOf("src")));
        }
      }
    };
    walk(join(here, "..", "src"));
    expect(found).toEqual([]);
  });
});

describe("the wait bar's slide (0.25.8)", () => {
  // KeyDerivationProgress names the class; the keyframes live here, in the stylesheet every
  // consumer loads, so the bar moves whatever a consumer's Tailwind build holds. A class with no
  // rule would leave a still stub on every page that shows the wait.
  it("defines the keyframes and the class that plays them", () => {
    expect(css).toMatch(/@keyframes facet-progress-slide\s*\{[^}]*translateX\(-100%\)[^}]*\}[^}]*translateX\(260%\)/);
    expect(rule(".facet-progress-slide")).toMatch(/animation:\s*facet-progress-slide 1\.3s ease-in-out infinite;/);
  });

  it("stands still when the visitor asked for reduced motion", () => {
    expect(css).toMatch(
      /@media \(prefers-reduced-motion: reduce\)\s*\{\s*\.facet-progress-slide\s*\{\s*animation:\s*none;\s*\}\s*\}/
    );
  });

  it("is the class the component names", () => {
    const src = readFileSync(join(here, "..", "src", "components", "KeyDerivationProgress.tsx"), "utf8");
    expect(src).toContain("facet-progress-slide");
    expect(src).not.toContain("animate-pulse");
  });
});

describe("a field the browser fills in keeps its own look (0.25.9)", () => {
  // Chrome, Safari and Firefox repaint a field they fill with `!important` in their own
  // stylesheet, which no page rule outranks. The rule clips their fill to the letters, paints
  // the letters and the caret in the field's ink and the field's own fill as an inset shadow,
  // from two variables with Facet's defaults. Measured with real fills in Chrome 145 and
  // Firefox 161 on 08-12-2026: each filled field equal to the same field typed.
  const MAIN = "input:-webkit-autofill,\ntextarea:-webkit-autofill,\nselect:-webkit-autofill";
  const decls = (body: string) =>
    Object.fromEntries(
      body
        .split(";")
        .map((d) => d.trim())
        .filter(Boolean)
        .map((d) => {
          const i = d.indexOf(":");
          return [d.slice(0, i).trim(), d.slice(i + 1).replace(/\s+/g, " ").trim()];
        })
    );
  const main = decls(rule(MAIN));
  const webkitBlock = css.match(
    /@supports selector\(:-webkit-autofill-and-obscured\)\s*\{\s*input:-webkit-autofill-strong-password-viewable,\s*input:-webkit-autofill-and-obscured\s*\{([^}]*)\}\s*\}/
  );

  it("clips the browser's fill to the letters and paints them, and the caret, in the field's ink", () => {
    expect(main["-webkit-background-clip"]).toBe("text");
    expect(main["background-clip"]).toBe("text");
    expect(main["-webkit-text-fill-color"]).toBe("var(--field-ink, rgb(var(--foreground)))");
    expect(main["caret-color"]).toBe("var(--field-ink, rgb(var(--foreground)))");
  });

  it("draws the field's own fill under the shadows it already has, so a focus ring stays", () => {
    const shadow = main["box-shadow"];
    expect(shadow.endsWith("inset 0 0 0 100vmax var(--field-fill, transparent) !important")).toBe(true);
    for (const v of ["--tw-inset-shadow", "--tw-inset-ring-shadow", "--tw-ring-offset-shadow", "--tw-ring-shadow", "--tw-shadow"]) {
      expect(shadow).toContain(`var(${v}, 0 0 #0000)`);
    }
  });

  it("keeps the field's own colours under the letters where the engine starts a transition", () => {
    expect(main["transition"]).toBe("background-color 0s 31536000s, color 0s 31536000s");
  });

  it("writes no colour rule of its own: the browser's !important would win it", () => {
    expect(main["background-color"]).toBeUndefined();
    expect(main["color"]).toBeUndefined();
  });

  it("keeps Safari-only states out of the main rule, in @supports with the same declarations", () => {
    // Chrome and Firefox drop a whole rule over a selector they do not know.
    expect(MAIN).not.toMatch(/strong-password|and-obscured/);
    expect(webkitBlock).not.toBeNull();
    expect(decls(webkitBlock![1])).toEqual(main);
  });
});

describe("Facet's own fields with a fill name it for the filled state (0.25.9)", () => {
  // An opaque fill on a native field: without the name, a filled field would show its ground.
  const dir = join(here, "..", "src", "components");
  const files = ["settings/ProfileSettings.tsx", "captcha/AudioChallenge.tsx", "captcha/VisualChallenge.tsx", "OtpInput.tsx", "shell/EntityPicker.tsx"];
  for (const f of files) {
    it(`${f}: every input or textarea with an opaque fill names it`, () => {
      const src = readFileSync(join(dir, f), "utf8");
      const fields = [...src.matchAll(/<(?:input|textarea)\b[\s\S]*?className=(?:"([^"]*)"|\{cn\(\s*"([^"]*)")/g)].map((m) => m[1] ?? m[2]);
      expect(fields.length).toBeGreaterThan(0);
      for (const cls of fields) {
        if (/\bbg-(card|background|neutral-\d+)(?![\w/])/.test(cls)) expect(cls).toMatch(/\[--field-fill:/);
      }
    });
  }
});
