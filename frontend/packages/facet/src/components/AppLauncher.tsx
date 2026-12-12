'use client'

import React, { useState, useRef, useEffect, useCallback } from 'react'
import { createPortal } from 'react-dom'
import { motion, AnimatePresence } from 'framer-motion'
import { GridIcon, ExternalLinkIcon } from '../icons'

export interface CipheraApp {
  id: string
  name: string
  description: string
  icon: string
  href: string
  isAvailable: boolean
  isExternal?: boolean
}

interface AppLauncherProps {
  apps: CipheraApp[]
  currentAppId: string
  onAppClick?: (app: CipheraApp) => void
  /** Where the dropdown opens relative to the trigger. Default: 'bottom' (header). Use 'right' for sidebar. */
  anchor?: 'bottom' | 'right'
  /** Injectable link renderer for framework-agnostic routing (e.g. Next.js Link). Defaults to <a>. */
  LinkComponent?: React.ComponentType<React.AnchorHTMLAttributes<HTMLAnchorElement>>
}

const DefaultLink = (props: React.AnchorHTMLAttributes<HTMLAnchorElement>) => <a {...props} />

export default function AppLauncher({ apps, currentAppId, onAppClick, anchor = 'bottom', LinkComponent = DefaultLink }: AppLauncherProps) {
  const [isOpen, setIsOpen] = useState(false)
  const dropdownRef = useRef<HTMLDivElement>(null)
  const panelRef = useRef<HTMLDivElement>(null)
  const buttonRef = useRef<HTMLButtonElement>(null)
  const [fixedPos, setFixedPos] = useState<{ left: number; top: number } | null>(null)

  // * Use apps in the order provided (Pulse, Auth)
  // * Current app is visually highlighted with orange border
  const sortedApps = apps

  const updatePosition = useCallback(() => {
    if (anchor === 'right' && buttonRef.current) {
      const rect = buttonRef.current.getBoundingClientRect()
      let top = rect.top
      if (panelRef.current) {
        const maxTop = window.innerHeight - panelRef.current.offsetHeight - 8
        top = Math.min(top, Math.max(8, maxTop))
      }
      setFixedPos({ left: rect.right + 8, top })
    }
  }, [anchor])

  useEffect(() => {
    function handleClickOutside(event: MouseEvent) {
      const target = event.target as Node
      if (
        dropdownRef.current && !dropdownRef.current.contains(target) &&
        (!panelRef.current || !panelRef.current.contains(target))
      ) {
        setIsOpen(false)
      }
    }
    document.addEventListener('mousedown', handleClickOutside)
    return () => document.removeEventListener('mousedown', handleClickOutside)
  }, [])

  useEffect(() => {
    if (isOpen) {
      updatePosition()
      requestAnimationFrame(() => updatePosition())
    }
  }, [isOpen, updatePosition])

  if (apps.length === 0) return null

  const dropdown = (
    <AnimatePresence>
      {isOpen && (
        <motion.div
          ref={panelRef}
          initial={{ opacity: 0, y: 10, scale: 0.95 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          exit={{ opacity: 0, y: 10, scale: 0.95 }}
          transition={{ duration: 0.15 }}
          className={`facet-glass rounded-none border overflow-hidden z-50 ${
            anchor === 'right'
              ? 'fixed w-72 origin-top-left'
              : 'fixed left-4 right-4 top-16 sm:absolute sm:left-auto sm:right-0 sm:top-full sm:mt-2 sm:w-72 origin-top-right'
          }`}
          style={anchor === 'right' && fixedPos ? { left: fixedPos.left, top: fixedPos.top } : undefined}
        >
          <div className="p-4">
            <div className="text-xs font-medium text-muted-foreground tracking-wider mb-3">
              Ciphera Apps
            </div>

            {/* All Apps Grid - Consistent order: Pulse, Auth. Current app highlighted with orange border */}
            <div className="grid grid-cols-3 gap-3">
              {sortedApps.map((app) => {
                const isCurrent = app.id === currentAppId
                return (
                  <LinkComponent
                    key={app.id}
                    href={app.href}
                    onClick={(e: React.MouseEvent<HTMLAnchorElement>) => {
                      if (isCurrent) {
                        e.preventDefault()
                        setIsOpen(false)
                        return
                      }
                      if (onAppClick) {
                        e.preventDefault()
                        onAppClick(app)
                      }
                      setIsOpen(false)
                    }}
                    target={!isCurrent && app.isExternal ? '_blank' : undefined}
                    rel={!isCurrent && app.isExternal ? 'noopener noreferrer' : undefined}
                    className={`group flex flex-col items-center gap-2 p-3 rounded-none transition-all ${
                      isCurrent
                        ? 'bg-neutral-800/50 cursor-default'
                        : 'hover:bg-neutral-800/50'
                    }`}
                  >
                    <div className="w-10 h-10 flex items-center justify-center shrink-0">
                      <img
                        src={app.icon}
                        alt={app.name}
                        className={`w-8 h-8 object-contain ${isCurrent ? 'opacity-100' : ''}`}
                      />
                    </div>
                    <span className="text-xs font-medium text-foreground text-center">
                      {app.name}
                    </span>
                  </LinkComponent>
                )
              })}
            </div>

            {/* View All Link */}
            <div className="h-px bg-border my-3" />
            <a
              href="https://ciphera.net/products"
              target="_blank"
              rel="noopener noreferrer"
              className="flex items-center justify-center gap-1 text-xs text-brand-orange hover:underline"
            >
              View all products
              <ExternalLinkIcon className="h-3 w-3" />
            </a>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  )

  return (
    <div className="relative" ref={dropdownRef}>
      <button
        ref={buttonRef}
        onClick={() => setIsOpen(!isOpen)}
        className="p-2 text-muted-foreground hover:text-foreground rounded-none hover:bg-neutral-800/50 transition-colors"
        aria-label="Ciphera Apps"
        aria-expanded={isOpen}
      >
        <GridIcon className="h-5 w-5" />
      </button>

      {anchor === 'right' && typeof document !== 'undefined'
        ? createPortal(dropdown, document.body)
        : dropdown}
    </div>
  )
}
