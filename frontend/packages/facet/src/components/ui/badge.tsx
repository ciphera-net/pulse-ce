import * as React from "react";
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../../utils/cn";

// Sharp status chip. The Facet invariant is `rounded-none` — status/role chips
// are squared rectangles, never pills. (Genuinely circular indicators — dots,
// avatars, spinners — stay `rounded-full`; those are not Badges.)
const badgeVariants = cva(
  "inline-flex items-center gap-1 rounded-none font-medium whitespace-nowrap [&_svg]:size-3 [&_svg]:shrink-0",
  {
    variants: {
      variant: {
        neutral: "bg-white/[0.06] text-neutral-400",
        brand: "bg-brand-orange/10 text-brand-orange",
        success: "bg-green-500/10 text-green-400",
        danger: "bg-red-500/10 text-red-400",
        warning: "bg-amber-500/10 text-amber-400",
      },
      size: {
        sm: "px-1.5 py-0.5 text-[10px]",
        md: "px-2 py-0.5 text-xs",
      },
    },
    defaultVariants: { variant: "neutral", size: "md" },
  }
);

export interface BadgeProps
  extends React.HTMLAttributes<HTMLSpanElement>,
    VariantProps<typeof badgeVariants> {}

const Badge = React.forwardRef<HTMLSpanElement, BadgeProps>(
  ({ className, variant, size, ...props }, ref) => (
    <span ref={ref} className={cn(badgeVariants({ variant, size, className }))} {...props} />
  )
);
Badge.displayName = "Badge";

export { Badge, badgeVariants };
