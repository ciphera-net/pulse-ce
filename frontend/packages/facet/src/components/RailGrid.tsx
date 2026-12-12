import * as React from "react";
import { cn } from "../utils/cn";

export interface RailGridProps extends React.HTMLAttributes<HTMLDivElement> {
  /**
   * Minimum tile width, in px, for a responsive auto-fill grid. Tiles grow to
   * fill the row via `minmax(minTileWidth, 1fr)`. Ignored when `columns` is set.
   * @default 180
   */
  minTileWidth?: number;
  /**
   * Fixed column count. When provided it overrides `minTileWidth` and lays the
   * grid out as `repeat(columns, minmax(0, 1fr))`.
   */
  columns?: number;
}

/**
 * RailGrid — the signature Facet grid-rail.
 *
 * A bordered CSS grid whose tiles are separated by a single-pixel gap
 * (`gap-px`). The grid paints `bg-border` behind that gap, so the surface
 * *bleeds through* between tiles as 1px hairline rules — one grid draws every
 * internal divider, with no per-tile borders and no doubled 2px seams where
 * cells meet. Tiles must paint an opaque surface (`bg-card`) for the hairlines
 * to read: use {@link RailGridTile} for the default tile, or set `bg-card`
 * yourself on custom children.
 *
 * Column layout is driven by inline style: `columns` for a fixed count,
 * otherwise `minTileWidth` for a responsive `auto-fill` track.
 *
 * Pure presentational — renders a plain `<div>` and forwards every attribute.
 * It sets **no** ARIA grid role by design: a layout wrapper that provides no
 * arrow-key roving must not claim `role="grid"`. Tiles carry their own
 * semantics, and `role` / `aria-*` pass straight through if a consumer wants to
 * mark the container up as a `list` (or similar) itself.
 */
export const RailGrid = React.forwardRef<HTMLDivElement, RailGridProps>(
  ({ minTileWidth = 180, columns, className, style, ...props }, ref) => {
    const gridTemplateColumns =
      columns != null
        ? `repeat(${columns}, minmax(0, 1fr))`
        : `repeat(auto-fill, minmax(${minTileWidth}px, 1fr))`;

    return (
      <div
        ref={ref}
        className={cn(
          "grid gap-px rounded-none border border-border bg-border",
          className
        )}
        // Consumer `style` spreads last so an explicit override still wins.
        style={{ gridTemplateColumns, ...style }}
        {...props}
      />
    );
  }
);
RailGrid.displayName = "RailGrid";

export type RailGridTileProps = React.HTMLAttributes<HTMLDivElement>;

/**
 * RailGridTile — convenience tile for {@link RailGrid}. Paints the default
 * opaque `bg-card` surface (with `p-4` padding) so the parent's `bg-border`
 * only shows through the 1px gap. Children of a RailGrid that do not use this
 * must set `bg-card` (or another opaque surface) themselves.
 */
export const RailGridTile = React.forwardRef<HTMLDivElement, RailGridTileProps>(
  ({ className, ...props }, ref) => (
    <div ref={ref} className={cn("bg-card p-4", className)} {...props} />
  )
);
RailGridTile.displayName = "RailGridTile";
