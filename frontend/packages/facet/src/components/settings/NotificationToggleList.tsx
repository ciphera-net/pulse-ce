'use client'

import React from 'react'
import { Toggle } from '../Toggle'

export interface NotificationOption {
  key: string
  label: string
  description: string
}

export interface NotificationToggleListProps {
  title: string
  description: string
  icon?: React.ReactNode
  options: NotificationOption[]
  values: Record<string, boolean>
  onToggle: (key: string) => void
}

export function NotificationToggleList({
  title,
  description,
  icon,
  options,
  values,
  onToggle,
}: NotificationToggleListProps) {
  return (
    <div>
      <div className="flex items-center gap-3 mb-6">
        {icon && (
          <div className="p-2 rounded-none bg-brand-orange/10">
            {icon}
          </div>
        )}
        <div>
          <h2 className="text-lg font-semibold text-foreground">{title}</h2>
          <p className="text-sm text-neutral-500">{description}</p>
        </div>
      </div>

      <div className="space-y-3">
        {options.map((item) => (
          <div
            key={item.key}
            className={`flex items-center justify-between p-4 border rounded-none transition-all duration-200 ${
              values[item.key]
                ? 'bg-brand-orange/10 border-brand-orange'
                : 'bg-card border-border'
            }`}
          >
            <div className="space-y-0.5">
              <span className={`block text-sm font-medium transition-colors duration-200 ${
                values[item.key] ? 'text-brand-orange' : 'text-foreground'
              }`}>
                {item.label}
              </span>
              <span className={`block text-xs transition-colors duration-200 ${
                values[item.key] ? 'text-brand-orange/80' : 'text-muted-foreground'
              }`}>
                {item.description}
              </span>
            </div>
            <Toggle checked={!!values[item.key]} onChange={() => onToggle(item.key)} />
          </div>
        ))}
      </div>
    </div>
  )
}
