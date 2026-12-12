"use client";

import type { ComponentType, ReactNode } from "react";
import { cn } from "../../utils/cn";

export interface PageHeaderProps {
  title: ReactNode;
  /** One line under the title. Sentence case, no trailing period. */
  description?: ReactNode;
  /** Buttons and controls, right-aligned on the title row. */
  actions?: ReactNode;
  /** Small print under the description — counts, timestamps, provenance. */
  meta?: ReactNode;
  icon?: ComponentType<{ className?: string }>;
  className?: string;
}

/**
 * The heading block at the top of a page's content.
 *
 * `title` renders as an h1 — one per page, which is what the breadcrumb above
 * it is not (the breadcrumb is navigation, this is the document's name).
 */
export function PageHeader({
  title,
  description,
  actions,
  meta,
  icon: Icon,
  className,
}: PageHeaderProps) {
  return (
    <header className={cn("flex flex-col gap-1", className)}>
      <div className="flex items-start justify-between gap-4">
        <div className="flex min-w-0 items-center gap-2">
          {Icon ? (
            <Icon className="h-5 w-5 shrink-0 text-muted-foreground" aria-hidden="true" />
          ) : null}
          <h1 className="truncate text-title-1 font-semibold text-foreground">{title}</h1>
        </div>
        {actions ? (
          <div className="flex shrink-0 items-center gap-2">{actions}</div>
        ) : null}
      </div>
      {description ? (
        <p className="text-body text-muted-foreground">{description}</p>
      ) : null}
      {meta ? <div className="text-caption text-muted-foreground">{meta}</div> : null}
    </header>
  );
}

export default PageHeader;
