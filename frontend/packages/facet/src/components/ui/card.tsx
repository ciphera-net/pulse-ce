"use client";

import * as React from "react";
import { cva, type VariantProps } from "class-variance-authority";
import { cn } from "../../utils/cn";

type CardContextType = { variant: "default" | "accent" };
const CardContext = React.createContext<CardContextType>({ variant: "default" });
const useCardContext = () => React.useContext(CardContext);

const cardVariants = cva("flex flex-col items-stretch text-card-foreground rounded-none", {
  variants: {
    variant: {
      default: "bg-card border border-border",
      accent: "bg-neutral-800 p-1",
    },
  },
  defaultVariants: { variant: "default" },
});

const cardHeaderVariants = cva(
  "flex items-center justify-between flex-wrap px-5 min-h-14 gap-2.5",
  {
    variants: { variant: { default: "border-b border-border", accent: "" } },
    defaultVariants: { variant: "default" },
  }
);

const cardContentVariants = cva("grow p-5", {
  variants: { variant: { default: "", accent: "bg-card rounded-none" } },
  defaultVariants: { variant: "default" },
});

const cardFooterVariants = cva("flex items-center px-5 min-h-14", {
  variants: { variant: { default: "border-t border-border", accent: "bg-card rounded-none mt-[2px]" } },
  defaultVariants: { variant: "default" },
});

function Card({
  className,
  variant = "default",
  ...props
}: React.HTMLAttributes<HTMLDivElement> & VariantProps<typeof cardVariants>) {
  return (
    <CardContext.Provider value={{ variant: variant || "default" }}>
      <div data-slot="card" className={cn(cardVariants({ variant }), className)} {...props} />
    </CardContext.Provider>
  );
}

function CardHeader({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  const { variant } = useCardContext();
  return <div data-slot="card-header" className={cn(cardHeaderVariants({ variant }), className)} {...props} />;
}

function CardContent({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  const { variant } = useCardContext();
  return <div data-slot="card-content" className={cn(cardContentVariants({ variant }), className)} {...props} />;
}

function CardFooter({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  const { variant } = useCardContext();
  return <div data-slot="card-footer" className={cn(cardFooterVariants({ variant }), className)} {...props} />;
}

function CardHeading({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div data-slot="card-heading" className={cn("space-y-1", className)} {...props} />;
}

// ComponentProps<'h2'> so a ref can move focus on stage transitions (auth pages).
function CardTitle({ className, ...props }: React.ComponentProps<"h2">) {
  return (
    <h2
      data-slot="card-title"
      className={cn("text-base font-semibold leading-none tracking-tight", className)}
      {...props}
    />
  );
}

function CardDescription({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div data-slot="card-description" className={cn("text-sm text-muted-foreground", className)} {...props} />;
}

export { Card, CardContent, CardDescription, CardFooter, CardHeader, CardHeading, CardTitle };
