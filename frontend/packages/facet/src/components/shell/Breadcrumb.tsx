"use client";

import { Fragment, type ComponentType, type ReactNode } from "react";
import { cn } from "../../utils/cn";
import { ChevronRightIcon } from "../../icons";
import type { LinkComponentType } from "../../types";

export interface BreadcrumbItem {
  /** Rendered label. A node, so a picker or switcher can occupy a crumb. */
  label: ReactNode;
  /** Omit to render static text rather than a link. */
  href?: string;
  icon?: ComponentType<{ className?: string }>;
  /** Stable key when several crumbs share a label. Defaults to the index. */
  key?: string;
}

export interface BreadcrumbProps {
  items: BreadcrumbItem[];
  /** Router link. Required only when at least one item carries an href. */
  LinkComponent?: LinkComponentType;
  /** Replaces the caret between crumbs. */
  separator?: ReactNode;
  className?: string;
  "aria-label"?: string;
}

/**
 * The app-chrome breadcrumb: a trail of crumbs, the last of which is the
 * current page and is never a link.
 *
 * Labels are nodes on purpose — a crumb may itself be a dropdown (an entity
 * picker, an app switcher) rather than text, which is how the trail stays one
 * row instead of growing a second control beside it.
 */
export function Breadcrumb({
  items,
  LinkComponent: Link,
  separator,
  className,
  "aria-label": ariaLabel = "Breadcrumb",
}: BreadcrumbProps) {
  if (items.length === 0) return null;

  const sep = separator ?? (
    <ChevronRightIcon className="h-3 w-3 shrink-0 text-neutral-600" aria-hidden="true" />
  );

  return (
    <nav
      aria-label={ariaLabel}
      className={cn("flex items-center gap-1 text-sm font-medium", className)}
    >
      {items.map((item, i) => {
        const isLast = i === items.length - 1;
        const Icon = item.icon;
        const body = (
          <>
            {Icon ? <Icon className="h-3.5 w-3.5 shrink-0" /> : null}
            {item.label}
          </>
        );

        return (
          <Fragment key={item.key ?? i}>
            {item.href && Link && !isLast ? (
              <Link
                href={item.href}
                className="inline-flex items-center gap-1 text-neutral-500 transition-colors duration-fast ease-apple hover:text-neutral-300"
              >
                {body}
              </Link>
            ) : (
              <span
                aria-current={isLast ? "page" : undefined}
                className={cn(
                  "inline-flex items-center gap-1",
                  isLast ? "text-neutral-400" : "text-neutral-500",
                )}
              >
                {body}
              </span>
            )}
            {!isLast ? sep : null}
          </Fragment>
        );
      })}
    </nav>
  );
}

export default Breadcrumb;
