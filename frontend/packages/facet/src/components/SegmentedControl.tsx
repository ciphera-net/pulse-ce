"use client";

/**
 * `SegmentedControl` is an alias of `Switcher` since 0.15.0.
 *
 * Same API, same track and segments, same keyboard contract; the one change is
 * that the selected surface is now ONE thumb that glides between segments
 * (`duration-base` on `ease-apple`) instead of a fill that jumps. At rest the
 * two are pixel-identical, so every existing consumer keeps its look and gains
 * the motion. New code should import `Switcher`.
 */
export {
  Switcher as SegmentedControl,
  type SwitcherProps as SegmentedControlProps,
  type SwitcherOption as SegmentedControlOption,
} from "./Switcher";
