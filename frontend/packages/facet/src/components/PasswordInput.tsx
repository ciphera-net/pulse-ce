'use client';

import React, { useState } from 'react';
import { EyeIcon, EyeOffIcon, LockIcon } from '../icons';
import { Input, type InputProps } from './ui/input';

export interface PasswordInputProps extends Omit<InputProps, 'type' | 'icon'> {
  label?: string;
  required?: boolean;
}

export const PasswordInput = React.forwardRef<HTMLInputElement, PasswordInputProps>(
  ({ className, label, required, error, ...props }, ref) => {
    const [showPassword, setShowPassword] = useState(false);

    return (
      <div className={className}>
        {label && (
          <label className="block mb-1.5 text-sm font-medium text-neutral-300">
            {label}
            {required && <span className="text-brand-orange text-xs ml-1">(Required)</span>}
          </label>
        )}
        <div className="relative group">
          <Input
            ref={ref}
            type={showPassword ? 'text' : 'password'}
            required={required}
            error={error}
            icon={<LockIcon className="w-5 h-5" />}
            className="pr-12"
            {...props}
          />

          <button
            type="button"
            onClick={() => setShowPassword(!showPassword)}
            className="absolute right-3 top-1/2 -translate-y-1/2 p-1.5 rounded-none text-neutral-500 hover:text-neutral-300 hover:bg-neutral-800 transition-colors duration-200 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            {showPassword ? (
              <EyeOffIcon className="w-5 h-5" />
            ) : (
              <EyeIcon className="w-5 h-5" />
            )}
          </button>
        </div>
      </div>
    );
  }
);

PasswordInput.displayName = 'PasswordInput';
