'use client'

import React, { useState, useEffect, useCallback } from 'react'
import { motion, AnimatePresence } from 'framer-motion'
import { XIcon, ChevronDownIcon, ExternalLinkIcon } from '../../icons'
import { cn } from '../../utils/cn'

export interface SettingsItem {
  id: string
  label: string
  content?: React.ReactNode
  href?: string
  external?: boolean
}

export interface SettingsSection {
  id: string
  label: string
  description?: string
  icon?: React.ComponentType<{ className?: string }>
  items: SettingsItem[]
  defaultExpanded?: boolean
}

export interface SettingsModalProps {
  open: boolean
  onClose: () => void
  sections: SettingsSection[]
  defaultSection?: string
  defaultItem?: string
  title?: string
}

function SectionHeader({
  section,
  isExpanded,
  onToggle,
}: {
  section: SettingsSection
  isExpanded: boolean
  onToggle: () => void
}) {
  const Icon = section.icon

  return (
    <button
      onClick={onToggle}
      className="w-full flex items-center gap-2 px-3 py-2 text-left rounded-none hover:bg-neutral-800 transition-colors group"
    >
      {Icon && (
        <Icon className="w-4 h-4 text-muted-foreground flex-shrink-0" />
      )}
      <span className="flex-1 min-w-0 text-sm font-medium text-foreground truncate">
        {section.label}
      </span>
      <motion.div
        animate={{ rotate: isExpanded ? 180 : 0 }}
        transition={{ duration: 0.2 }}
        className="flex-shrink-0"
      >
        <ChevronDownIcon className="w-4 h-4 text-muted-foreground" />
      </motion.div>
    </button>
  )
}

const scrollbarStyles = `
  .settings-scrollbar::-webkit-scrollbar {
    width: 6px;
  }
  .settings-scrollbar::-webkit-scrollbar-track {
    background: transparent;
  }
  .settings-scrollbar::-webkit-scrollbar-thumb {
    background-color: rgba(150, 150, 150, 0.3);
    border-radius: 3px;
  }
  .settings-scrollbar::-webkit-scrollbar-thumb:hover {
    background-color: rgba(150, 150, 150, 0.5);
  }
  .settings-scrollbar {
    scrollbar-width: thin;
    scrollbar-color: rgba(150, 150, 150, 0.3) transparent;
  }
`

export function SettingsModal({
  open,
  onClose,
  sections,
  defaultSection,
  defaultItem,
  title = 'Settings',
}: SettingsModalProps) {
  const [expandedSections, setExpandedSections] = useState<Set<string>>(new Set())
  const [activeItemId, setActiveItemId] = useState<string | null>(null)

  // Initialize expanded sections and active item when modal opens
  useEffect(() => {
    if (open) {
      const initialExpanded = new Set<string>()

      // Expand sections that have defaultExpanded or contain the default item
      for (const section of sections) {
        if (section.defaultExpanded) {
          initialExpanded.add(section.id)
        }
        if (defaultSection && section.id === defaultSection) {
          initialExpanded.add(section.id)
        }
      }

      // If a defaultItem is provided, find and expand its section
      if (defaultItem) {
        for (const section of sections) {
          if (section.items.some((item) => item.id === defaultItem)) {
            initialExpanded.add(section.id)
            break
          }
        }
      }

      // If nothing is expanded yet, expand the first section
      if (initialExpanded.size === 0 && sections.length > 0) {
        const firstId = sections[0]?.id
        if (firstId) initialExpanded.add(firstId)
      }

      setExpandedSections(initialExpanded)

      // Set active item
      if (defaultItem) {
        setActiveItemId(defaultItem)
      } else {
        // Select the first non-external item from the first expanded section
        const firstExpandedSection = sections.find((s) =>
          initialExpanded.has(s.id)
        )
        const firstSelectableItem = firstExpandedSection?.items.find(
          (item) => !item.href
        )
        setActiveItemId(firstSelectableItem?.id ?? null)
      }
    }
  }, [open, sections, defaultSection, defaultItem])

  // Handle escape key
  const handleKeyDown = useCallback(
    (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        onClose()
      }
    },
    [onClose]
  )

  useEffect(() => {
    if (open) {
      document.addEventListener('keydown', handleKeyDown)
      return () => document.removeEventListener('keydown', handleKeyDown)
    }
  }, [open, handleKeyDown])

  // Lock body scroll when modal is open
  useEffect(() => {
    if (open) {
      const originalOverflow = document.body.style.overflow
      document.body.style.overflow = 'hidden'
      return () => {
        document.body.style.overflow = originalOverflow
      }
    }
  }, [open])

  const toggleSection = (sectionId: string) => {
    setExpandedSections((prev) => {
      const next = new Set(prev)
      if (next.has(sectionId)) {
        next.delete(sectionId)
      } else {
        next.add(sectionId)
      }
      return next
    })
  }

  // Find the active item's content
  const activeContent = (() => {
    if (!activeItemId) return null
    for (const section of sections) {
      const item = section.items.find((i) => i.id === activeItemId)
      if (item?.content) return item.content
    }
    return null
  })()

  return (
    <AnimatePresence>
      {open && (
        <>
          {/* Backdrop */}
          <motion.div
            initial={{ opacity: 0 }}
            animate={{ opacity: 1 }}
            exit={{ opacity: 0 }}
            onClick={onClose}
            className="fixed inset-0 bg-black/60 z-50"
          />

          {/* Custom scrollbar styles */}
          <style dangerouslySetInnerHTML={{ __html: scrollbarStyles }} />

          {/* Modal container */}
          <div className="fixed inset-0 flex items-center justify-center p-4 z-50 pointer-events-none">
            <motion.div
              initial={{ opacity: 0, scale: 0.95, y: 20 }}
              animate={{ opacity: 1, scale: 1, y: 0 }}
              exit={{ opacity: 0, scale: 0.95, y: 20 }}
              className={cn(
                'facet-glass-layer relative z-0 rounded-none border w-full max-w-[900px] pointer-events-auto overflow-hidden',
                'flex flex-col h-[85vh] max-h-[600px]'
              )}
            >
              {/* Header */}
              <div className="flex items-center justify-between px-6 py-4 border-b border-border flex-shrink-0">
                <h2 className="text-lg font-bold text-foreground">
                  {title}
                </h2>
                <button
                  onClick={onClose}
                  className="p-1 text-muted-foreground hover:text-foreground rounded-none hover:bg-neutral-800 transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                >
                  <XIcon className="w-5 h-5" />
                </button>
              </div>

              {/* Body: sidebar + content */}
              <div className="flex flex-1 min-h-0">
                {/* Sidebar */}
                <div className="w-64 border-r border-border overflow-y-auto flex-shrink-0 p-2 settings-scrollbar">
                  {sections.map((section) => {
                    const isExpanded = expandedSections.has(section.id)

                    return (
                      <div key={section.id} className="mb-1">
                        <SectionHeader
                          section={section}
                          isExpanded={isExpanded}
                          onToggle={() => toggleSection(section.id)}
                        />

                        <AnimatePresence initial={false}>
                          {isExpanded && (
                            <motion.div
                              initial={{ height: 0, opacity: 0 }}
                              animate={{ height: 'auto', opacity: 1 }}
                              exit={{ height: 0, opacity: 0 }}
                              transition={{ duration: 0.2 }}
                              className="overflow-hidden"
                            >
                              <div className="pl-4 py-1 space-y-0.5">
                                {section.items.map((item) => {
                                  if (item.href) {
                                    return (
                                      <a
                                        key={item.id}
                                        href={item.href}
                                        target={
                                          item.external ? '_blank' : undefined
                                        }
                                        rel={
                                          item.external
                                            ? 'noopener noreferrer'
                                            : undefined
                                        }
                                        className="flex items-center gap-2 w-full px-3 py-1.5 text-sm text-muted-foreground rounded-none hover:bg-neutral-800 transition-colors"
                                      >
                                        <span className="truncate flex-1">
                                          {item.label}
                                        </span>
                                        {item.external && (
                                          <ExternalLinkIcon className="w-3.5 h-3.5 flex-shrink-0 text-muted-foreground" />
                                        )}
                                      </a>
                                    )
                                  }

                                  const isActive = activeItemId === item.id

                                  return (
                                    <button
                                      key={item.id}
                                      onClick={() => setActiveItemId(item.id)}
                                      className={cn(
                                        'w-full text-left px-3 py-1.5 text-sm rounded-none transition-colors truncate',
                                        isActive
                                          ? 'bg-accent/10 text-accent font-medium'
                                          : 'text-muted-foreground hover:bg-neutral-800'
                                      )}
                                    >
                                      {item.label}
                                    </button>
                                  )
                                })}
                              </div>
                            </motion.div>
                          )}
                        </AnimatePresence>
                      </div>
                    )
                  })}
                </div>

                {/* Content area */}
                <div className="flex-1 overflow-y-auto p-6 settings-scrollbar">
                  {activeContent}
                </div>
              </div>
            </motion.div>
          </div>
        </>
      )}
    </AnimatePresence>
  )
}
