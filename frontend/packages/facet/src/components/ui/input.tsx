import * as React from "react";
import { cn } from "../../utils/cn";

export interface InputProps extends React.InputHTMLAttributes<HTMLInputElement> {
  error?: string;
  icon?: React.ReactNode;
}

interface InputFieldProps extends React.InputHTMLAttributes<HTMLInputElement> {
  /** Draws the destructive border and marks the field invalid. */
  error?: string;
  /** The error line's id, added to any `aria-describedby` passed in. */
  errorId?: string;
  /** Makes room for a leading icon. */
  hasIcon?: boolean;
}

/**
 * The `<input>` itself, with Facet's classes. `Input` draws it inside its wrapper; `InputGroupInput` draws it bare,
 * as a direct child of `InputGroup`, whose `:has()` and flex rules need the input there.
 */
const InputField = React.forwardRef<HTMLInputElement, InputFieldProps>(
  ({ className, type, error, errorId, hasIcon, "aria-describedby": ariaDescribedBy, ...props }, ref) => {
    const describedBy =
      [ariaDescribedBy, errorId].filter(Boolean).join(" ") || undefined;
    return (
      <input
        type={type}
        ref={ref}
        aria-invalid={error ? true : undefined}
        aria-describedby={describedBy}
        className={cn(
          "flex h-11 w-full rounded-none border bg-transparent px-3.5 py-1 text-base transition-colors duration-fast ease-apple file:border-0 file:bg-transparent file:text-sm file:font-medium file:text-foreground placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50 md:text-sm",
          error ? "border-destructive focus-visible:ring-destructive" : "border-input",
          hasIcon && "pl-11",
          className
        )}
        {...props}
      />
    );
  }
);
InputField.displayName = "InputField";

/**
 * One tree whatever `error` and `icon` are: the wrapper is always drawn and the `<input>` is always its second child,
 * so React keeps the same element when the error line or the icon comes or goes. A new element would drop the focus,
 * the caret and, in an uncontrolled field, the typed text. The wrapper is `relative` only while an icon or an error
 * line shows, as it always was then; bare, it is a plain full-width block, so nothing around the field changes.
 */
const Input = React.forwardRef<HTMLInputElement, InputProps>(
  ({ error, icon, ...props }, ref) => {
    const autoId = React.useId();
    const errorId = error ? `${props.id ?? autoId}-error` : undefined;
    return (
      <div className={icon || error ? "relative w-full" : "w-full"}>
        {icon ? (
          <div className="pointer-events-none absolute left-3.5 top-1/2 -translate-y-1/2 text-muted-foreground">
            {icon}
          </div>
        ) : null}
        <InputField ref={ref} error={error} errorId={errorId} hasIcon={!!icon} {...props} />
        {error ? (
          <p id={errorId} className="ml-1 mt-1 text-xs font-medium text-destructive">
            {error}
          </p>
        ) : null}
      </div>
    );
  }
);
Input.displayName = "Input";

export { Input, InputField };
