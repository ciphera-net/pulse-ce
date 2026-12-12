'use client'

import React, { useState } from 'react'
import { PlusIcon, UserIcon, BoxIcon, CheckIcon } from '../icons'

export interface OrganizationSwitcherProps {
  orgs: any[]
  activeOrgId: string | null
  onSwitch: (orgId: string | null) => void
  onCreate?: () => void
  createHref?: string
  allowPersonalOrganization?: boolean
  /**
   * The words for the list's heading and its create action. They belong to the
   * app: Facet does not know what an app calls its container ("Teams",
   * "Workspaces"). The defaults are the historical words, so omitting this
   * renders exactly what earlier versions did.
   */
  labels?: OrganizationSwitcherLabels
}

export interface OrganizationSwitcherLabels {
  /** Heading above the list. Default "Organizations". */
  heading?: string
  /** The create action. Default "Create Organization". */
  create?: string
}

export default function OrganizationSwitcher({
  orgs,
  activeOrgId,
  onSwitch,
  onCreate,
  createHref,
  allowPersonalOrganization = true,
  labels,
}: OrganizationSwitcherProps) {
  const heading = labels?.heading ?? 'Organizations'
  const createLabel = labels?.create ?? 'Create Organization'
  const [switching, setSwitching] = useState<string | null>(null)

  const handleSwitch = async (orgId: string | null) => {
    setSwitching(orgId || 'personal')
    try {
      await onSwitch(orgId)
    } catch (err) {
      console.error('Failed to switch organization', err)
    } finally {
      setSwitching(null)
    }
  }

  return (
    // No border, padding or margin of its own, and no space between two rows: a menu's rows reach its edges, and
    // the menu it stands in draws the hairline after it (UserMenu's sections are divided by the panel).
    <div>
      {/* A section heading is chrome, not code: sans, never font-mono. */}
      <div className="px-4 pb-1.5 pt-3 text-xs text-muted-foreground">
        {heading}
      </div>

      {/* Personal organization context */}
      {allowPersonalOrganization && (
        <button
            onClick={() => handleSwitch(null)}
            className={`w-full flex items-center justify-between px-4 py-2 text-sm rounded-none transition-colors group ${
                !activeOrgId ? 'bg-neutral-800' : 'hover:bg-neutral-800/50'
            }`}
        >
            <div className="flex items-center gap-2">
            <div className="h-5 w-5 rounded-none bg-neutral-700 flex items-center justify-center">
                <UserIcon className="h-3 w-3 text-muted-foreground" />
            </div>
            <span className="text-muted-foreground">Personal</span>
            </div>
            <div className="flex items-center gap-2">
                {switching === 'personal' && <span className="text-xs text-muted-foreground">Loading...</span>}
                {!activeOrgId && !switching && <CheckIcon className="h-4 w-4 text-muted-foreground" />}
            </div>
        </button>
      )}

      {/* Organization list */}
      {orgs.map((org) => (
        <button
          key={org.organization_id}
          onClick={() => handleSwitch(org.organization_id)}
          className={`w-full flex items-center justify-between px-4 py-2 text-sm rounded-none transition-colors ${
            activeOrgId === org.organization_id ? 'bg-neutral-800' : 'hover:bg-neutral-800/50'
          }`}
        >
          <div className="flex items-center gap-2">
            <div className="h-5 w-5 rounded-none bg-brand-orange/10 flex items-center justify-center">
              <BoxIcon className="h-3 w-3 text-brand-orange" />
            </div>
            <span className="text-muted-foreground truncate max-w-[140px]">
              {org.organization_name}
            </span>
          </div>
          <div className="flex items-center gap-2">
            {switching === org.organization_id && <span className="text-xs text-muted-foreground">Loading...</span>}
            {activeOrgId === org.organization_id && !switching && <CheckIcon className="h-4 w-4 text-muted-foreground" />}
          </div>
        </button>
      ))}

      {/* Create New */}
      {(onCreate || createHref) && (
        createHref ? (
            <a
                href={createHref}
                className="w-full flex items-center gap-2 px-4 py-2 text-sm text-muted-foreground hover:text-brand-orange hover:bg-brand-orange/10 rounded-none transition-colors"
            >
                <div className="h-5 w-5 rounded-none border border-dashed border-border flex items-center justify-center">
                <PlusIcon className="h-3 w-3" />
                </div>
                <span>{createLabel}</span>
            </a>
        ) : (
            <button
                onClick={onCreate}
                className="w-full flex items-center gap-2 px-4 py-2 text-sm text-muted-foreground hover:text-brand-orange hover:bg-brand-orange/10 rounded-none transition-colors"
            >
                <div className="h-5 w-5 rounded-none border border-dashed border-border flex items-center justify-center">
                <PlusIcon className="h-3 w-3" />
                </div>
                <span>{createLabel}</span>
            </button>
        )
      )}
    </div>
  )
}
