import { tokens } from "./tokens";

/** Serialize the Facet tokens into a `:root { … }` CSS custom-property block.
 *  Variable names are prefixed `--facet-` to avoid collisions in consuming apps. */
export function toCssVariables(): string {
  const t = tokens;
  // tokens.fontSize tuples are intentionally NOT emitted here — they are
  // Tailwind-shaped [size, config] pairs consumed directly by facet-tailwind.
  // Likewise the redundant 0px radius steps (sm/md/lg/xl/2xl/3xl) are only
  // needed by the Tailwind preset; CSS emits --facet-radius + -full only.
  const lines: string[] = [
    `--facet-radius: ${t.radius.DEFAULT};`,
    `--facet-radius-full: ${t.radius.full};`,
    `--facet-bg: ${t.color.bg};`,
    `--facet-surface: ${t.color.surface};`,
    `--facet-line: ${t.color.line.DEFAULT};`,
    `--facet-line-strong: ${t.color.line.strong};`,
    `--facet-line-hover: ${t.color.line.hover};`,
    `--facet-fg: ${t.color.fg};`,
    `--facet-muted: ${t.color.muted};`,
    `--facet-muted-strong: ${t.color.mutedStrong};`,
    `--facet-brand: ${t.color.brand.DEFAULT};`,
    `--facet-brand-rgb: ${t.color.brand.rgb};`,
    `--facet-brand-hover: ${t.color.brand.hover};`,
    `--facet-brand-button: ${t.color.brand.button};`,
    `--facet-brand-button-hover: ${t.color.brand.buttonHover};`,
    `--facet-pos: ${t.color.pos};`,
    `--facet-neg: ${t.color.neg};`,
    `--facet-font-display: ${t.font.display.join(", ")};`,
    `--facet-font-sans: ${t.font.sans.join(", ")};`,
    `--facet-font-mono: ${t.font.mono.join(", ")};`,
    `--facet-ease-apple: ${t.motion.ease.apple};`,
    `--facet-duration-fast: ${t.motion.duration.fast};`,
    `--facet-duration-base: ${t.motion.duration.base};`,
    `--facet-duration-slow: ${t.motion.duration.slow};`,
    `--facet-duration-gentle: ${t.motion.duration.gentle};`,
  ];
  return `:root {\n  ${lines.join("\n  ")}\n}\n`;
}
