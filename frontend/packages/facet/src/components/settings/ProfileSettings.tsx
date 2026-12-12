'use client'

import { useState, useEffect } from 'react'
import { motion, AnimatePresence } from 'framer-motion'
import { Toggle } from '../Toggle'
import {
  UserIcon,
  LockIcon,
  MailIcon,
  CheckIcon,
  AlertTriangleIcon,
  XIcon,
  SettingsIcon,
  BoxIcon,
  DownloadIcon,
  CopyIcon,
  DeviceMobileIcon,
  LockClosedIcon
} from '../../icons'
import { Button } from '../ui/button'
import { Badge } from '../ui/badge'
import { Input } from '../ui/input'
import { PasswordInput } from '../PasswordInput'
import { toast } from '../Toast'

export interface Session {
  id: string
  /** @deprecated Server now sends `display_hint` instead. Kept optional for backward compatibility. */
  user_agent?: string
  /** Server-rendered display string like "Firefox on macOS". Privacy-preserving — server never stores raw UA. */
  display_hint?: string
  ip_address?: string
  client_ip?: string
  /** Server-side hash of IP for grouping without storing the raw IP. */
  ip_hash?: string
  created_at: string
  expires_at?: string
  is_current?: boolean
}

export interface Setup2FAResponse {
  secret: string
  qr_code: string
}

export interface Verify2FAResponse {
  recovery_codes?: string[]
}

export interface RegenerateCodesResponse {
  recovery_codes: string[]
}

export interface ProfileSettingsProps {
  user: {
    email: string
    display_name?: string
    totp_enabled: boolean
    preferences?: {
      email_notifications?: {
        new_file_received: boolean
        file_downloaded: boolean
        login_alerts: boolean
        password_alerts: boolean
        two_factor_alerts: boolean
      }
    }
  }
  onUpdateProfile: (email: string, currentPasswordDerived: string, newDerivedKey: string) => Promise<void>
  /** Two-stage email-change ceremony (Iris Phase 0 #1, ruled 29-08-2026:
   * Direction A — inline ledger). When provided, the email form runs the
   * ceremony instead of the legacy immediate save: the password prompt's
   * confirm calls `onRequest` (host runs a REAL re-auth + stage-1 request),
   * and while `pending` is set the form is replaced by an inline pending
   * panel with resend/cancel.
   *
   * `pending` deliberately lives with the HOST, not here and not the server:
   * id-backend is zero-knowledge and never holds a readable address, so the
   * only party that can display "confirmation sent to X" is the client that
   * just typed X. A reload therefore returns to the plain form — the change
   * still completes from the emailed link regardless.
   *
   * When absent, the legacy onUpdateProfile path renders unchanged. */
  emailChange?: {
    pending: { newEmail: string } | null
    onRequest: (newEmail: string, password: string) => Promise<void>
    onResend?: () => Promise<void>
    onCancel?: () => void
  }
  onUpdateDisplayName?: (displayName: string) => Promise<void>
  onUpdatePassword: (currentPasswordDerived: string, newDerivedKey: string) => Promise<void>
  onDeleteAccount: (passwordDerived: string) => Promise<void>
  onDeleteAllFiles?: () => Promise<void>
  onSetup2FA: () => Promise<Setup2FAResponse>
  onVerify2FA: (code: string) => Promise<Verify2FAResponse>
  onDisable2FA: (passwordDerived: string, secondFactor: { totp_code?: string; recovery_code?: string }) => Promise<void>
  /** * Regenerate recovery codes. Like disable-2FA this is a pure second-factor op
   * (the backend requires a TOTP code and ignores the password), so the second
   * factor is passed alongside the derived key. Hosts on legacy backends that only
   * read the password can ignore `secondFactor`. */
  onRegenerateRecoveryCodes: (passwordDerived: string, secondFactor: { totp_code?: string; recovery_code?: string }) => Promise<RegenerateCodesResponse>
  onGetSessions: () => Promise<{ sessions: Session[] }>
  onRevokeSession: (sessionId: string) => Promise<void>
  onUpdatePreferences: (prefs: any) => Promise<void>
  deriveAuthKey: (password: string, email: string) => Promise<string>
  refreshUser: () => Promise<void>
  logout: () => void
  renderPreferences?: React.ReactNode
  notificationOptions?: {
    key: string
    label: string
    description: string
  }[]
  /** * Passkey (WebAuthn) handlers - when provided, shows Passkeys section in Security tab */
  onRegisterPasskey?: () => Promise<void>
  onListPasskeys?: () => Promise<{ credentials: { id: string; createdAt: string; display_name?: string | null; prf_enabled?: boolean }[] }>
  onDeletePasskey?: (credentialId: string) => Promise<void>
  /** Rename a passkey. OPTIONAL and independently gated: when it is absent the
   *  rows render exactly as before, so a host on an older backend (or one that
   *  has not wired PATCH /webauthn/credentials/:id) loses nothing.
   *
   *  A name is the ONLY thing that distinguishes one passkey from another in
   *  this list — the id is a base64url credential handle and the date is just a
   *  date — so without rename a user who adds a second device has two
   *  indistinguishable rows and no safe way to remove the right one. */
  onRenamePasskey?: (credentialId: string, displayName: string) => Promise<void>
  /** When provided, the component uses this tab instead of its own internal state */
  activeTab?: 'profile' | 'security' | 'preferences' | 'danger-zone'
  /** When true, hides the internal sidebar and outer layout, rendering only the content panel */
  hideNav?: boolean
  /** Called when the component would change its internal tab (for external state sync) */
  onTabChange?: (tab: 'profile' | 'security' | 'preferences') => void
  /** When true, hides email notification toggles from the Preferences tab (use when rendering them elsewhere) */
  hideNotifications?: boolean
  /** When true, removes the outer card border/shadow (for use inside SettingsModal) */
  borderless?: boolean
  /** When true, hides the Danger Zone from the Profile tab (use when rendering it as a separate sidebar item) */
  hideDangerZone?: boolean
}

const DEFAULT_NOTIFICATION_OPTIONS = [
  { key: 'login_alerts', label: 'Login Activity', description: 'New device sign-ins and suspicious login attempts.' },
  { key: 'password_alerts', label: 'Password Changes', description: 'Password changes and session revocations.' },
  { key: 'two_factor_alerts', label: 'Two-factor authentication', description: '2FA enabled, disabled, and recovery code changes.' },
]

export default function ProfileSettings({
  user,
  onUpdateProfile,
  emailChange,
  onUpdateDisplayName,
  onUpdatePassword,
  onDeleteAccount,
  onDeleteAllFiles,
  onSetup2FA,
  onVerify2FA,
  onDisable2FA,
  onRegenerateRecoveryCodes,
  onGetSessions,
  onRevokeSession,
  onUpdatePreferences,
  deriveAuthKey,
  refreshUser,
  logout,
  renderPreferences,
  notificationOptions = DEFAULT_NOTIFICATION_OPTIONS,
  onRegisterPasskey,
  onListPasskeys,
  onDeletePasskey,
  onRenamePasskey,
  activeTab: externalTab,
  hideNav,
  onTabChange,
  hideNotifications,
  borderless,
  hideDangerZone,
}: ProfileSettingsProps) {
  const [internalTab, setInternalTab] = useState<'profile' | 'security' | 'preferences' | 'danger-zone'>(externalTab ?? 'profile')
  const currentTab = externalTab ?? internalTab
  const handleTabChange = (tab: 'profile' | 'security' | 'preferences') => {
    onTabChange?.(tab)
    if (externalTab === undefined) {
      setInternalTab(tab)
    }
  }
  
  // Profile State
  const [email, setEmail] = useState(user?.email || '')
  const [isEmailDirty, setIsEmailDirty] = useState(false)
  const [loadingProfile, setLoadingProfile] = useState(false)
  const [displayName, setDisplayName] = useState(user?.display_name ?? '')
  const [isDisplayNameDirty, setIsDisplayNameDirty] = useState(false)
  const [loadingDisplayName, setLoadingDisplayName] = useState(false)

  // Update email when user data loads
  useEffect(() => {
    if (user?.email) {
      setEmail(user.email)
      setIsEmailDirty(false)
    }
  }, [user?.email])

  // Update display name when user data loads
  useEffect(() => {
    setDisplayName(user?.display_name ?? '')
    setIsDisplayNameDirty(false)
  }, [user?.display_name])
  
  // Email Password Prompt State
  const [showEmailPasswordPrompt, setShowEmailPasswordPrompt] = useState(false)
  const [emailConfirmPassword, setEmailConfirmPassword] = useState('')

  // Security State
  const [currentPassword, setCurrentPassword] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')
  const [loadingSecurity, setLoadingSecurity] = useState(false)
  const [securityError, setSecurityError] = useState<string | null>(null)

  // 2FA State
  const [show2FASetup, setShow2FASetup] = useState(false)
  const [twoFAData, setTwoFAData] = useState<Setup2FAResponse | null>(null)
  const [twoFACode, setTwoFACode] = useState('')
  const [loading2FA, setLoading2FA] = useState(false)
  const [showDisable2FAPrompt, setShowDisable2FAPrompt] = useState(false)
  const [disable2FAPassword, setDisable2FAPassword] = useState('')
  const [disable2FACode, setDisable2FACode] = useState('')
  const [disable2FAUseRecovery, setDisable2FAUseRecovery] = useState(false)

  // Recovery Codes State
  const [recoveryCodes, setRecoveryCodes] = useState<string[]>([])
  const [showRecoveryCodes, setShowRecoveryCodes] = useState(false)
  const [showRegenerateConfirm, setShowRegenerateConfirm] = useState(false)
  const [regeneratePassword, setRegeneratePassword] = useState('')
  const [regenerateCode, setRegenerateCode] = useState('')

  // Account Deletion State
  const [showDeletePrompt, setShowDeletePrompt] = useState(false)
  const [deletePassword, setDeletePassword] = useState('')
  const [deleteConfirmText, setDeleteConfirmText] = useState('')
  const [loadingDelete, setLoadingDelete] = useState(false)
  const [deleteError, setDeleteError] = useState<string | null>(null)

  // Sessions State
  const [sessions, setSessions] = useState<Session[]>([])
  const [loadingSessions, setLoadingSessions] = useState(false)
  const [revokingSessionId, setRevokingSessionId] = useState<string | null>(null)

  // Passkeys State
  const [passkeys, setPasskeys] = useState<{ id: string; createdAt: string; display_name?: string | null; prf_enabled?: boolean }[]>([])
  const [loadingPasskeys, setLoadingPasskeys] = useState(false)
  const [registeringPasskey, setRegisteringPasskey] = useState(false)
  const [deletingPasskeyId, setDeletingPasskeyId] = useState<string | null>(null)
  const [renamingPasskeyId, setRenamingPasskeyId] = useState<string | null>(null)
  const [renameDraft, setRenameDraft] = useState('')
  const [savingRenameId, setSavingRenameId] = useState<string | null>(null)

  // Notification Preferences State
  const [emailNotifications, setEmailNotifications] = useState<Record<string, boolean>>({})

  // Initialize preferences from user object
  useEffect(() => {
    if (user?.preferences?.email_notifications) {
      setEmailNotifications(user.preferences.email_notifications)
    } else {
      // Initialize default state from options if user prefs are empty
      const defaults = notificationOptions.reduce((acc, option) => ({
        ...acc,
        [option.key]: true // Default to true or whatever logic
      }), {})
      setEmailNotifications(defaults)
    }
  }, [user, notificationOptions])

  const handleToggleNotification = async (key: keyof typeof emailNotifications) => {
    const newState = {
      ...emailNotifications,
      [key]: !emailNotifications[key]
    }
    setEmailNotifications(newState)

    try {
      await onUpdatePreferences({
        email_notifications: newState
      })
    } catch (err) {
      toast.error('Failed to update preferences')
      // Revert on error
      setEmailNotifications(prev => ({
        ...prev,
        [key]: !prev[key]
      }))
    }
  }

  const handleUpdateDisplayName = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!onUpdateDisplayName || !isDisplayNameDirty) return
    setLoadingDisplayName(true)
    try {
      await onUpdateDisplayName(displayName.trim())
      toast.success('Display name updated')
      await refreshUser()
      setIsDisplayNameDirty(false)
    } catch (err: any) {
      toast.error(err.message || 'Failed to update display name')
    } finally {
      setLoadingDisplayName(false)
    }
  }

  const handleUpdateProfile = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!email || email === user?.email) return
    
    // Show password prompt if not visible
    if (!showEmailPasswordPrompt) {
      setShowEmailPasswordPrompt(true)
      return
    }

    // Actual submission with password
    setLoadingProfile(true)

    // ── Ceremony path (Direction A). The host proves the password with a real
    // re-auth and sends the confirmation link; NOTHING about the account has
    // changed when this resolves. The field snaps back to the current address
    // (the truth) and the pending panel — driven by the host's `pending` prop —
    // takes over the story.
    if (emailChange) {
      try {
        await emailChange.onRequest(email, emailConfirmPassword)
        toast.success('Confirmation link sent — check the new inbox.')
        setShowEmailPasswordPrompt(false)
        setEmailConfirmPassword('')
        setEmail(user?.email || '')
        setIsEmailDirty(false)
      } catch (err: any) {
        toast.error(err.message || 'Could not send the confirmation link. Nothing has changed.')
        console.error(err)
      } finally {
        setLoadingProfile(false)
      }
      return
    }

    try {
      // Do NOT hard-return/throw on a missing `user.email`. Hosts that own the
      // ceremony (e.g. OPAQUE re-auth) intercept `deriveAuthKey` to capture the
      // raw password by call order, then run their own crypto inside
      // `onUpdateProfile`. We keep calling `deriveAuthKey` (current email, then
      // new email) so that capture seam keeps working for every host, and pass
      // the derived keys through for legacy hosts (id-frontend) that consume
      // them directly. If the host cannot proceed it throws → the catch below
      // surfaces an explicit toast; nothing silently no-ops.
      const authEmail = user?.email ?? ''

      const currentDerivedKey = await deriveAuthKey(emailConfirmPassword, authEmail)
      const newDerivedKey = await deriveAuthKey(emailConfirmPassword, email) // Derive with NEW email

      await onUpdateProfile(email, currentDerivedKey, newDerivedKey)
      
      toast.success('Profile updated successfully. Please verify your new email.')
      await refreshUser()
      setShowEmailPasswordPrompt(false)
      setEmailConfirmPassword('')
      setIsEmailDirty(false)
    } catch (err: any) {
      toast.error(err.message || 'Failed to update profile')
      console.error(err)
    } finally {
      setLoadingProfile(false)
    }
  }

  const handleUpdatePassword = async (e: React.FormEvent) => {
    e.preventDefault()
    setSecurityError(null)

    if (newPassword !== confirmPassword) {
      setSecurityError('New passwords do not match')
      return
    }

    if (newPassword.length < 12) {
      setSecurityError('Password must be at least 12 characters')
      return
    }

    setLoadingSecurity(true)
    try {
      // Do NOT hard-return/throw on a missing `user.email`. Hosts that own the
      // ceremony (OPAQUE re-auth) intercept `deriveAuthKey` to capture the raw
      // passwords by call order, then run their own crypto inside
      // `onUpdatePassword`. We keep calling `deriveAuthKey` in order (current,
      // then new) so that capture seam keeps working, and pass the derived keys
      // through for legacy hosts (id-frontend) that consume them directly. A
      // host that cannot proceed throws → the catch below surfaces it.
      const authEmail = user?.email ?? ''

      const currentDerivedKey = await deriveAuthKey(currentPassword, authEmail)
      const newDerivedKey = await deriveAuthKey(newPassword, authEmail)

      await onUpdatePassword(currentDerivedKey, newDerivedKey)
      
      toast.success('Password updated successfully')
      setCurrentPassword('')
      setNewPassword('')
      setConfirmPassword('')
    } catch (err: any) {
      toast.error(err.message || 'Failed to update password')
      setSecurityError(err.message || 'Failed to update password')
    } finally {
      setLoadingSecurity(false)
    }
  }

  const handleDeleteAccount = async (e: React.FormEvent) => {
    e.preventDefault()
    setDeleteError(null)
    setLoadingDelete(true)

    try {
      // Do NOT hard-return/throw on a missing `user.email`. When an email is
      // present (id-frontend) we derive the legacy auth key exactly as before;
      // when it is absent (an OPAQUE host that re-auths inside its own
      // `onDeleteAccount` callback) we pass the raw password through so the host
      // can drive the ceremony itself. Either way the host decides — nothing
      // silently no-ops, and a host that cannot proceed throws below.
      const derivedKey = user?.email
        ? await deriveAuthKey(deletePassword, user.email)
        : deletePassword

      // 2. Delete all files first (clean up resources) - Optional
      if (onDeleteAllFiles) {
        try {
          await onDeleteAllFiles()
        } catch (err) {
          console.warn('Failed to delete user files, proceeding with account deletion anyway', err)
        }
      }

      // 3. Delete account
      await onDeleteAccount(derivedKey)

      toast.success('Account deleted successfully')
      
      // 4. Logout and redirect
      logout()
    } catch (err: any) {
      setDeleteError(err.message || 'Failed to delete account')
      toast.error(err.message || 'Failed to delete account')
    } finally {
      setLoadingDelete(false)
    }
  }

  const handleStart2FASetup = async () => {
    setLoading2FA(true)
    try {
      const data = await onSetup2FA()
      setTwoFAData(data)
      setShow2FASetup(true)
    } catch (err: any) {
      toast.error('Failed to start 2FA setup')
    } finally {
      setLoading2FA(false)
    }
  }

  const handleVerify2FA = async (e: React.FormEvent) => {
    e.preventDefault()
    setLoading2FA(true)
    try {
      const res = await onVerify2FA(twoFACode)
      toast.success('2FA enabled successfully')
      setShow2FASetup(false)
      setTwoFAData(null)
      setTwoFACode('')
      
      if (res.recovery_codes) {
        setRecoveryCodes(res.recovery_codes)
        setShowRecoveryCodes(true)
      }

      await refreshUser()
    } catch (err: any) {
      toast.error('Invalid code. Please try again.')
    } finally {
      setLoading2FA(false)
    }
  }

  const handleDisable2FA = async (e: React.FormEvent) => {
    e.preventDefault()
    // No email precondition: disabling 2FA is a pure second-factor operation —
    // the backend ignores the password entirely. Previously this returned
    // silently when `user.email` was empty (an OPAQUE host with no in-session
    // email), so the host's `onDisable2FA` callback never ran and the user got
    // no feedback. Always run and let the host decide.
    setLoading2FA(true)
    try {
      // When an email is present (id-frontend) derive the legacy auth key so
      // existing hosts are unaffected; when absent, pass the raw password
      // through — the host may ignore it (the second factor is what matters).
      const derivedKey = user?.email
        ? await deriveAuthKey(disable2FAPassword, user.email)
        : disable2FAPassword
      const secondFactor = disable2FAUseRecovery
        ? { recovery_code: disable2FACode }
        : { totp_code: disable2FACode }
      await onDisable2FA(derivedKey, secondFactor)
      toast.success('2FA disabled successfully')
      setShowDisable2FAPrompt(false)
      setDisable2FAPassword('')
      setDisable2FACode('')
      setDisable2FAUseRecovery(false)
      await refreshUser()
    } catch (err: any) {
      toast.error(err?.message?.includes('Invalid') ? 'Invalid password or code' : 'Failed to disable 2FA')
    } finally {
      setLoading2FA(false)
    }
  }

  const handleRegenerateCodes = async (e: React.FormEvent) => {
    e.preventDefault()
    // No email precondition: regenerating recovery codes is a pure
    // second-factor operation (the backend ignores the password). Previously
    // this returned silently when `user.email` was empty, swallowing the whole
    // flow with no user feedback. Always run and let the host decide.
    setLoading2FA(true)
    try {
      // Derive the legacy auth key when an email is present (id-frontend);
      // otherwise pass the raw password through for the host to handle.
      const derivedKey = user?.email
        ? await deriveAuthKey(regeneratePassword, user.email)
        : regeneratePassword
      // The backend regenerate path validates a TOTP code (the password is
      // bound-but-unused), so pass it as the second factor — same shape as
      // onDisable2FA. No recovery-code fallback here: the endpoint accepts a TOTP
      // code only.
      const res = await onRegenerateRecoveryCodes(derivedKey, { totp_code: regenerateCode })
      setRecoveryCodes(res.recovery_codes)
      setShowRecoveryCodes(true)
      setShowRegenerateConfirm(false)
      setRegeneratePassword('')
      setRegenerateCode('')
      toast.success('Recovery codes regenerated')
    } catch (err: unknown) {
      toast.error(err instanceof Error && err.message?.includes('Invalid') ? 'Invalid code' : 'Failed to regenerate codes')
    } finally {
      setLoading2FA(false)
    }
  }

  const copyCodes = () => {
    navigator.clipboard.writeText(recoveryCodes.join('\n'))
    toast.success('Codes copied to clipboard')
  }

  const downloadCodes = () => {
    const content = `Ciphera 2FA Recovery Codes\n\nSave these codes securely. Each can only be used once.\n\n${recoveryCodes.join('\n')}`
    const blob = new Blob([content], { type: 'text/plain' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = 'ciphera-recovery-codes.txt'
    a.click()
    URL.revokeObjectURL(url)
    toast.success('Recovery codes downloaded')
  }

  // Load sessions
  const loadSessions = async () => {
    setLoadingSessions(true)
    try {
      const data = await onGetSessions()
      setSessions(data.sessions)
    } catch (err: any) {
      toast.error('Failed to load sessions')
      console.error(err)
    } finally {
      setLoadingSessions(false)
    }
  }

  // Load sessions when security tab is active
  useEffect(() => {
    if (currentTab === 'security') {
      loadSessions()
      if (onListPasskeys) {
        setLoadingPasskeys(true)
        onListPasskeys()
          .then((data) => setPasskeys(data.credentials ?? []))
          .catch(() => toast.error('Failed to load passkeys'))
          .finally(() => setLoadingPasskeys(false))
      }
    }
  }, [currentTab, onListPasskeys])

  const handleRevokeSession = async (sessionId: string) => {
    const session = sessions.find(s => s.id === sessionId)
    const isCurrentSession = session?.is_current

    if (isCurrentSession) {
      if (!confirm('This will log you out of this device. Continue?')) {
        return
      }
    }

    setRevokingSessionId(sessionId)
    try {
      await onRevokeSession(sessionId)
      toast.success('Session revoked successfully')
      
      // If current session was revoked, logout immediately
      if (isCurrentSession) {
        setTimeout(() => {
          logout()
        }, 1000)
      } else {
        // Reload sessions list for other sessions
        await loadSessions()
      }
    } catch (err: any) {
      toast.error('Failed to revoke session')
      console.error(err)
    } finally {
      setRevokingSessionId(null)
    }
  }

  // Parse user agent to get browser and device info.
  // Defensive: returns "Unknown" everywhere if the server didn't send a UA
  // (newer id-backends omit raw UA for privacy and send `display_hint`
  // instead — see the session render below).
  const parseUserAgent = (ua: string | undefined | null) => {
    let browser = 'Unknown Browser'
    let device = 'Unknown Device'
    let os = 'Unknown OS'

    if (!ua || typeof ua !== 'string') {
      return { browser, os, device }
    }

    // Browser detection
    if (ua.includes('Chrome') && !ua.includes('Edg')) {
      browser = 'Chrome'
    } else if (ua.includes('Firefox')) {
      browser = 'Firefox'
    } else if (ua.includes('Safari') && !ua.includes('Chrome')) {
      browser = 'Safari'
    } else if (ua.includes('Edg')) {
      browser = 'Edge'
    } else if (ua.includes('Opera') || ua.includes('OPR')) {
      browser = 'Opera'
    }

    // OS detection
    if (ua.includes('Windows')) {
      os = 'Windows'
    } else if (ua.includes('Mac OS X') || ua.includes('Macintosh')) {
      os = 'macOS'
    } else if (ua.includes('Linux')) {
      os = 'Linux'
    } else if (ua.includes('Android')) {
      os = 'Android'
    } else if (ua.includes('iOS') || ua.includes('iPhone') || ua.includes('iPad')) {
      os = 'iOS'
    }

    // Device detection
    if (ua.includes('Mobile') || ua.includes('Android') || ua.includes('iPhone')) {
      device = 'Mobile'
    } else if (ua.includes('Tablet') || ua.includes('iPad')) {
      device = 'Tablet'
    } else {
      device = 'Desktop'
    }

    return { browser, os, device }
  }

  const formatDate = (dateString: string) => {
    const date = new Date(dateString)
    return new Intl.DateTimeFormat('en-US', {
      month: 'short',
      day: 'numeric',
      year: 'numeric',
      hour: 'numeric',
      minute: '2-digit',
    }).format(date)
  }

  if (!user) return null

  const contentPanel = (
    <>
            {currentTab === 'preferences' && (
              <div className="space-y-8">
                {!hideNotifications && (
                  <>
                    <div>
                      <h2 className="text-xl font-semibold text-foreground mb-1">Email Notifications</h2>
                      <p className="text-sm text-muted-foreground">Choose what emails you want to receive.</p>

                      <div className="mt-4 space-y-3">
                        {notificationOptions.map((item) => (
                          <div key={item.key} className="flex items-center justify-between p-4 bg-card border border-border rounded-none">
                            <div>
                              <span className="block text-sm font-medium text-foreground">{item.label}</span>
                              <span className="block text-xs text-muted-foreground">{item.description}</span>
                            </div>
                            <Toggle
                              checked={!!emailNotifications[item.key]}
                              onChange={() => handleToggleNotification(item.key)}
                            />
                          </div>
                        ))}
                      </div>
                    </div>
                  </>
                )}

                {renderPreferences && (
                  <>
                    <hr className="border-border" />
                    {renderPreferences}
                  </>
                )}
              </div>
            )}

            {currentTab === 'profile' && (
              <div className="space-y-12">
                <div className="space-y-6">
                  <div>
                    <h2 className="text-xl font-semibold text-foreground mb-1">Profile Information</h2>
                    <p className="text-sm text-muted-foreground">Your display name and email.</p>
                  </div>

                  {onUpdateDisplayName && (
                    <form onSubmit={handleUpdateDisplayName} className="space-y-4">
                      <div className="space-y-1.5">
                        <label className="block text-sm font-medium text-foreground/70">
                          Display name
                        </label>
                        <Input
                          type="text"
                          value={displayName}
                          onChange={(e) => {
                            const val = e.target.value.slice(0, 100)
                            setDisplayName(val)
                            setIsDisplayNameDirty(val !== (user?.display_name ?? ''))
                          }}
                          placeholder="How you'd like to be called"
                          maxLength={100}
                          icon={<UserIcon className="w-5 h-5" />}
                        />
                      </div>
                      <div className="flex justify-end">
                        <Button
                          type="submit"
                          disabled={!isDisplayNameDirty || loadingDisplayName}
                          isLoading={loadingDisplayName}
                        >
                          <CheckIcon className="w-4 h-4 mr-2" />
                          Save display name
                        </Button>
                      </div>
                    </form>
                  )}

                  <form onSubmit={handleUpdateProfile} className="space-y-4">
                    <div className="space-y-1.5">
                      <label className="block text-sm font-medium text-foreground/70">
                        Email Address
                      </label>
                      <div className="relative group">
                        <Input
                          type="email"
                          value={email}
                          disabled={!!emailChange?.pending}
                          className={emailChange?.pending ? 'opacity-60' : undefined}
                          onChange={(e) => {
                            setEmail(e.target.value)
                            setIsEmailDirty(e.target.value !== user.email)
                          }}
                          icon={<MailIcon className="w-5 h-5" />}
                        />
                      </div>
                      {emailChange && !emailChange.pending && (
                        <p className="text-xs text-muted-foreground pt-1">
                          Changing your address takes a password check and a confirmation from the new inbox. Nothing changes until you confirm.
                        </p>
                      )}
                    </div>
                    {!emailChange?.pending && (
                      <div className="flex justify-end">
                        <Button
                          type="submit"
                          disabled={!isEmailDirty || loadingProfile}
                          isLoading={loadingProfile}
                        >
                          <CheckIcon className="w-4 h-4 mr-2" />
                          {emailChange ? 'Send confirmation link' : 'Save email'}
                        </Button>
                      </div>
                    )}
                  </form>
                  {/* Direction A: the inline ledger. The dot carries the state;
                      the field above keeps the CURRENT (true) address. */}
                  {emailChange?.pending && (
                    <div className="border border-border p-4 space-y-3">
                      <div className="flex items-center gap-2">
                        <span aria-hidden="true" className="w-2 h-2 rounded-full bg-amber-500 shrink-0" />
                        <span className="text-sm font-medium text-foreground">
                          Confirmation sent to <span className="font-medium text-foreground">{emailChange.pending.newEmail}</span>
                        </span>
                      </div>
                      <p className="text-sm text-muted-foreground">
                        Open the link in that inbox to finish — it expires in 30 minutes. Until then, everything stays on your current address.
                      </p>
                      <p className="text-sm text-muted-foreground">
                        Your current address has been sent a heads-up with a way to object.
                      </p>
                      <div className="flex justify-end gap-3 pt-1">
                        {emailChange.onCancel && (
                          <button
                            type="button"
                            onClick={emailChange.onCancel}
                            className="px-4 py-2 text-sm font-medium text-foreground/70 hover:bg-neutral-800 rounded-none transition-colors"
                          >
                            Cancel request
                          </button>
                        )}
                        {emailChange.onResend && (
                          <button
                            type="button"
                            onClick={() => emailChange.onResend?.().then(
                              () => toast.success('Confirmation link re-sent.'),
                              (err: any) => toast.error(err.message || 'Could not resend the link.'),
                            )}
                            className="px-4 py-2 text-sm font-medium border border-border text-foreground/70 hover:bg-neutral-800 rounded-none transition-colors"
                          >
                            Resend link
                          </button>
                        )}
                      </div>
                    </div>
                  )}
                </div>

                {!hideDangerZone && (
                  <div className="space-y-6">
                    <div>
                      <h2 className="text-xl font-semibold text-red-500 mb-1">Danger zone</h2>
                      <p className="text-sm text-muted-foreground">Irreversible actions for your account.</p>
                    </div>

                    <div className="p-4 border border-red-900/50 bg-red-900/10 rounded-none flex items-center justify-between">
                      <div>
                        <h3 className="font-medium text-red-200">Delete Account</h3>
                        <p className="text-sm text-red-300 mt-1">Permanently delete your account and all data.</p>
                      </div>
                      <button
                        onClick={() => setShowDeletePrompt(true)}
                        className="px-4 py-2 bg-card border border-red-900 text-red-400 rounded-none hover:bg-red-900/20 transition-colors text-sm font-medium"
                      >
                        Delete Account
                      </button>
                    </div>
                  </div>
                )}
              </div>
            )}

            {currentTab === 'danger-zone' && (
              <div className="space-y-6">
                <div>
                  <h2 className="text-xl font-semibold text-red-500 mb-1">Danger zone</h2>
                  <p className="text-sm text-muted-foreground">Irreversible actions for your account.</p>
                </div>

                <div className="p-4 border border-red-900/50 bg-red-900/10 rounded-none flex items-center justify-between">
                  <div>
                    <h3 className="font-medium text-red-200">Delete Account</h3>
                    <p className="text-sm text-red-300 mt-1">Permanently delete your account and all data.</p>
                  </div>
                  <button
                    onClick={() => setShowDeletePrompt(true)}
                    className="px-4 py-2 bg-card border border-red-900 text-red-400 rounded-none hover:bg-red-900/20 transition-colors text-sm font-medium"
                  >
                    Delete Account
                  </button>
                </div>
              </div>
            )}

            {currentTab === 'security' && (
              <div className="space-y-12">
                {/* 2FA Section */}
                <div className="space-y-6">
                   <div>
                    <h2 className="text-xl font-semibold text-foreground mb-1">Two-factor authentication</h2>
                    <p className="text-sm text-muted-foreground">Add an extra layer of security to your account.</p>
                  </div>

                  <div className="space-y-4">
                    <div className="p-4 bg-card rounded-none border border-border">
                      <div className="flex items-center justify-between">
                        <div className="flex items-center gap-3">
                          <div className="p-2 bg-neutral-800 rounded-none text-neutral-400">
                            <DeviceMobileIcon className="w-6 h-6" />
                          </div>
                          <div>
                            <h3 className="font-medium text-foreground">Authenticator app</h3>
                            <p className="text-sm text-muted-foreground">Use any authenticator app that supports TOTP, such as 2FAS or Aegis.</p>
                          </div>
                        </div>
                        
                        {user.totp_enabled ? (
                          <button
                            onClick={() => setShowDisable2FAPrompt(true)}
                            disabled={loading2FA}
                            className="px-4 py-2 bg-red-600 text-white rounded-none font-medium hover:bg-red-700 transition-colors"
                          >
                            Disable 2FA
                          </button>
                        ) : (
                          <button
                            onClick={handleStart2FASetup}
                            disabled={loading2FA}
                            className="px-4 py-2 bg-foreground text-background rounded-none font-medium hover:bg-foreground/90 transition-colors"
                          >
                            Enable 2FA
                          </button>
                        )}
                      </div>

                      <AnimatePresence>
                        {show2FASetup && twoFAData && (
                          <motion.div
                            initial={{ opacity: 0, height: 0 }}
                            animate={{ opacity: 1, height: 'auto' }}
                            exit={{ opacity: 0, height: 0 }}
                            className="mt-6 pt-6 border-t border-border overflow-hidden"
                          >
                            <div className="grid md:grid-cols-2 gap-8">
                              <div className="flex justify-center bg-card p-4 rounded-none border border-border">
                                {/* QR Code */}
                                <img src={twoFAData.qr_code} alt="2FA QR Code" className="w-48 h-48 object-contain" />
                              </div>
                              <div className="space-y-4">
                                <div>
                                  <h4 className="font-medium text-foreground mb-2">1. Scan QR Code</h4>
                                  <p className="text-sm text-muted-foreground">
                                    Open your authenticator app and scan the image.
                                  </p>
                                </div>
                                
                                <div>
                                  <h4 className="font-medium text-foreground mb-2">2. Enter Code</h4>
                                  <form onSubmit={handleVerify2FA} className="flex gap-2">
                                    <input
                                      type="text"
                                      maxLength={6}
                                      value={twoFACode}
                                      onChange={(e) => setTwoFACode(e.target.value.replace(/\D/g, ''))}
                                      placeholder="000000"
                                      className="w-32 px-3 py-2 text-center tracking-widest font-mono text-lg border border-border rounded-none bg-card [--field-fill:rgb(var(--card))] focus-visible:border-brand-orange outline-none text-foreground"
                                    />
                                    <button
                                      type="submit"
                                      disabled={twoFACode.length !== 6 || loading2FA}
                                      className="px-4 py-2 bg-brand-orange text-white rounded-none font-medium hover:bg-brand-orange/90 transition-colors disabled:opacity-50"
                                    >
                                      Verify
                                    </button>
                                  </form>
                                </div>

                                <div className="pt-2">
                                  <p className="text-xs text-neutral-400 font-mono break-all">
                                    Secret: {twoFAData.secret}
                                  </p>
                                </div>
                              </div>
                            </div>
                          </motion.div>
                        )}
                      </AnimatePresence>
                    </div>

                    {user.totp_enabled && (
                      <div className="p-4 bg-card rounded-none border border-border">
                        <div className="flex items-center justify-between">
                          <div className="flex items-center gap-3">
                            <div className="p-2 bg-neutral-800 rounded-none text-neutral-500">
                              <BoxIcon className="w-6 h-6" />
                            </div>
                            <div>
                              <h3 className="font-medium text-foreground">Recovery codes</h3>
                              <p className="text-sm text-muted-foreground">
                                Generate backup codes in case you lose access to your device.
                              </p>
                            </div>
                          </div>
                          <button
                            onClick={() => setShowRegenerateConfirm(true)}
                            className="px-4 py-2 border border-border text-foreground rounded-none font-medium hover:bg-neutral-800 transition-colors"
                          >
                            Regenerate Codes
                          </button>
                        </div>
                      </div>
                    )}
                  </div>
                </div>

                {onRegisterPasskey && onListPasskeys && onDeletePasskey && (
                  <>
                    <hr className="border-border" />
                    <div className="space-y-6">
                      <div>
                        <h2 className="text-xl font-semibold text-foreground mb-1">Passkeys</h2>
                        <p className="text-sm text-muted-foreground">Sign in with Face ID, Touch ID, or a security key.</p>
                      </div>
                      <div className="p-4 bg-card rounded-none border border-border">
                        <div className="flex items-center justify-between mb-4">
                          <div className="flex items-center gap-3">
                            <div className="p-2 bg-neutral-800 rounded-none text-neutral-400">
                              <LockClosedIcon className="w-6 h-6" />
                            </div>
                            <div>
                              <h3 className="font-medium text-foreground">Passkeys</h3>
                              <p className="text-sm text-muted-foreground">Use your device or security key to sign in without a password.</p>
                            </div>
                          </div>
                          <button
                            onClick={async () => {
                              setRegisteringPasskey(true)
                              try {
                                await onRegisterPasskey()
                                toast.success('Passkey added')
                                const data = await onListPasskeys()
                                setPasskeys(data.credentials)
                              } catch (err: unknown) {
                                toast.error(err instanceof Error ? err.message : 'Failed to add passkey')
                              } finally {
                                setRegisteringPasskey(false)
                              }
                            }}
                            disabled={registeringPasskey}
                            className="px-4 py-2 bg-foreground text-background rounded-none font-medium hover:bg-foreground/90 transition-colors disabled:opacity-50"
                          >
                            {registeringPasskey ? 'Adding…' : 'Add passkey'}
                          </button>
                        </div>
                        {loadingPasskeys ? (
                          <div className="animate-pulse h-12 rounded-none bg-neutral-700" />
                        ) : passkeys.length > 0 ? (
                          <ul className="space-y-2">
                            {passkeys.map((pk) => (
                              <li
                                key={pk.id}
                                className="flex items-center justify-between py-2 px-3 bg-neutral-800 rounded-none border border-border"
                              >
                                {renamingPasskeyId === pk.id && onRenamePasskey ? (
                                  <form
                                    className="flex flex-1 items-center gap-2"
                                    onSubmit={async (e) => {
                                      e.preventDefault()
                                      const next = renameDraft.trim()
                                      // An empty name is not a rename — the server
                                      // requires display_name, and a blank one would
                                      // put the row back to the generic 'Passkey'
                                      // label the user was trying to get away from.
                                      //
                                      // ⚠️ The GATE is the Save button's `disabled`,
                                      // not this line: HTML implicit submission does
                                      // nothing when the default button is disabled
                                      // (measured in jsdom, and per spec), so Enter
                                      // cannot reach here either. This is
                                      // defence-in-depth for the day someone makes
                                      // Save always-enabled — it is NOT covered by a
                                      // test, because nothing can currently reach it.
                                      if (!next || savingRenameId) return
                                      setSavingRenameId(pk.id)
                                      try {
                                        await onRenamePasskey(pk.id, next)
                                        setPasskeys((prev) =>
                                          prev.map((c) => (c.id === pk.id ? { ...c, display_name: next } : c))
                                        )
                                        toast.success('Passkey renamed')
                                        setRenamingPasskeyId(null)
                                      } catch (err: unknown) {
                                        // Stays open on failure so the typed name is
                                        // not lost and the user can retry.
                                        toast.error(err instanceof Error ? err.message : 'Failed to rename passkey')
                                      } finally {
                                        setSavingRenameId(null)
                                      }
                                    }}
                                  >
                                    {/* The width rule sits on this box, the row's flex item: Input draws its own
                                        full-width wrapper around the field. */}
                                    <div className="w-full max-w-xs">
                                      <Input
                                        value={renameDraft}
                                        onChange={(e) => setRenameDraft(e.target.value)}
                                        placeholder="Passkey name"
                                        aria-label="Passkey name"
                                        maxLength={64}
                                        autoFocus
                                        disabled={savingRenameId === pk.id}
                                        className="h-8 text-sm"
                                      />
                                    </div>
                                    <button
                                      type="submit"
                                      disabled={savingRenameId === pk.id || !renameDraft.trim()}
                                      className="text-sm text-foreground hover:text-foreground/80 disabled:opacity-50"
                                    >
                                      {savingRenameId === pk.id ? 'Saving…' : 'Save'}
                                    </button>
                                    <button
                                      type="button"
                                      onClick={() => setRenamingPasskeyId(null)}
                                      disabled={savingRenameId === pk.id}
                                      className="text-sm text-muted-foreground hover:text-foreground disabled:opacity-50"
                                    >
                                      Cancel
                                    </button>
                                  </form>
                                ) : (
                                  <>
                                    <div className="flex items-center gap-2">
                                      <span className="text-sm font-medium text-foreground">
                                        {pk.display_name || 'Passkey'}
                                      </span>
                                      {pk.prf_enabled && (
                                        <Badge variant="success" size="sm">Passwordless</Badge>
                                      )}
                                      <span className="text-xs text-neutral-500">
                                        {pk.createdAt ? new Date(pk.createdAt).toLocaleDateString() : ''}
                                      </span>
                                    </div>
                                    <div className="flex items-center gap-3">
                                      {onRenamePasskey && (
                                        <button
                                          type="button"
                                          onClick={() => {
                                            setRenameDraft(pk.display_name || '')
                                            setRenamingPasskeyId(pk.id)
                                          }}
                                          disabled={deletingPasskeyId === pk.id}
                                          className="text-sm text-muted-foreground hover:text-foreground disabled:opacity-50"
                                        >
                                          Rename
                                        </button>
                                      )}
                                      <button
                                        type="button"
                                        onClick={async () => {
                                          setDeletingPasskeyId(pk.id)
                                          try {
                                            await onDeletePasskey(pk.id)
                                            toast.success('Passkey removed')
                                            setPasskeys((prev) => prev.filter((c) => c.id !== pk.id))
                                          } catch (err: unknown) {
                                            toast.error(err instanceof Error ? err.message : 'Failed to remove passkey')
                                          } finally {
                                            setDeletingPasskeyId(null)
                                          }
                                        }}
                                        disabled={deletingPasskeyId === pk.id}
                                        className="text-sm text-red-400 hover:text-red-300 disabled:opacity-50"
                                      >
                                        {deletingPasskeyId === pk.id ? 'Removing…' : 'Remove'}
                                      </button>
                                    </div>
                                  </>
                                )}
                              </li>
                            ))}
                          </ul>
                        ) : (
                          <p className="text-sm text-muted-foreground">No passkeys yet. Add one to sign in quickly.</p>
                        )}
                      </div>
                    </div>
                  </>
                )}

                <hr className="border-border" />

                <form onSubmit={handleUpdatePassword} className="space-y-6">
                  <div>
                    <h2 className="text-xl font-semibold text-foreground mb-1">Password</h2>
                    {/* 🔑 THE SIGN-OUT IS PART OF THE ACTION, so it is said where
                        the action is described — not in a toast afterwards, and
                        not in a confirmation dialog nobody asked for. Every
                        session is revoked server-side on success, including the
                        one reading this sentence, and somebody deciding whether
                        to change their password is entitled to know that before
                        they start. Approved 09-09-2026 in the settings-ceremonies
                        round; both surviving mocks carried it. */}
                    <p className="text-sm text-muted-foreground">
                      Update your password to keep your account secure. Changing it signs you out of every device, including this one.
                    </p>
                  </div>

                  {securityError && (
                    <div className="p-4 bg-red-900/10 border border-red-900/20 rounded-none flex items-start gap-3 text-red-400">
                      <AlertTriangleIcon className="w-5 h-5 shrink-0 mt-0.5" />
                      <span className="text-sm font-medium">{securityError}</span>
                    </div>
                  )}

                  <div className="space-y-4">
                    <PasswordInput
                      label="Current Password"
                      value={currentPassword}
                      onChange={(e) => setCurrentPassword(e.target.value)}
                      placeholder="Enter current password"
                      required
                    />
                    <hr className="border-border my-4" />
                    <PasswordInput
                      label="New Password"
                      value={newPassword}
                      onChange={(e) => setNewPassword(e.target.value)}
                      placeholder="Enter new password"
                      required
                    />
                    <PasswordInput
                      label="Confirm New Password"
                      value={confirmPassword}
                      onChange={(e) => setConfirmPassword(e.target.value)}
                      placeholder="Confirm new password"
                      required
                    />
                  </div>

                  <div className="pt-4 border-t border-border flex justify-end">
                    <Button
                      type="submit"
                      disabled={!currentPassword || !newPassword || !confirmPassword || loadingSecurity}
                      isLoading={loadingSecurity}
                    >
                      <CheckIcon className="w-4 h-4 mr-2" />
                      Update Password
                    </Button>
                  </div>
                </form>

                <hr className="border-border" />

                {/* Active Sessions Section */}
                <div className="space-y-6">
                  <div>
                    <h2 className="text-xl font-semibold text-foreground mb-1">Active sessions</h2>
                    <p className="text-sm text-muted-foreground">Manage devices that are currently signed in to your account.</p>
                  </div>

                  {loadingSessions ? (
                    <div className="flex items-center justify-center py-8">
                      <div className="w-6 h-6 border-2 border-brand-orange/30 border-t-brand-orange rounded-full animate-spin" />
                    </div>
                  ) : sessions.length === 0 ? (
                    <div className="p-4 bg-card rounded-none border border-border text-center text-muted-foreground">
                      No active sessions found.
                    </div>
                  ) : (
                    <div className="space-y-3">
                      {sessions.map((session) => {
                        // Prefer the server-rendered display_hint (e.g. "Firefox on macOS")
                        // when present — newer id-backends omit raw UA for privacy.
                        // Fall back to client-side parseUserAgent on the raw user_agent
                        // for backward compat with older backends.
                        const parsed = parseUserAgent(session.user_agent)
                        const headline = session.display_hint || `${parsed.browser} on ${parsed.os}`
                        const subline = session.display_hint
                          ? null
                          : `${parsed.device} • ${session.client_ip || 'Unknown IP'}`
                        const isCurrent = session.is_current

                        return (
                          <div
                            key={session.id}
                            className={`p-4 rounded-none border transition-all duration-200 ${
                              isCurrent
                                ? 'bg-brand-orange/5 border-brand-orange/30'
                                : 'bg-card border-border'
                            }`}
                          >
                            <div className="flex items-start justify-between gap-4">
                              <div className="flex-1 space-y-1">
                                <div className="flex items-center gap-2">
                                  <span className="font-medium text-foreground">
                                    {headline}
                                  </span>
                                  {isCurrent && (
                                    <Badge variant="brand">Current Session</Badge>
                                  )}
                                </div>
                                <div className="text-sm text-muted-foreground space-y-0.5">
                                  {subline && <div>{subline}</div>}
                                  <div>Signed in {formatDate(session.created_at)}</div>
                                  {session.expires_at && (
                                    <div>Expires {formatDate(session.expires_at)}</div>
                                  )}
                                </div>
                              </div>
                              {!isCurrent && (
                                <button
                                  onClick={() => handleRevokeSession(session.id)}
                                  disabled={revokingSessionId === session.id}
                                  className="px-3 py-1.5 text-sm font-medium text-red-400 hover:bg-red-900/20 rounded-none transition-colors disabled:opacity-50"
                                >
                                  {revokingSessionId === session.id ? 'Revoking...' : 'Revoke'}
                                </button>
                              )}
                            </div>
                          </div>
                        )
                      })}
                    </div>
                  )}
                </div>
              </div>
            )}

            {/* Email Password Confirmation Modal - fixed so it centers in viewport when tab is scrolled */}
            <AnimatePresence>
              {showEmailPasswordPrompt && (
                <motion.div
                  initial={{ opacity: 0 }}
                  animate={{ opacity: 1 }}
                  exit={{ opacity: 0 }}
                  className="fixed inset-0 z-50 flex items-center justify-center bg-neutral-900/90 p-4 pointer-events-none"
                >
                  <motion.div
                    initial={{ scale: 0.95, opacity: 0 }}
                    animate={{ scale: 1, opacity: 1 }}
                    exit={{ scale: 0.95, opacity: 0 }}
                    className="facet-glass w-full max-w-sm p-6 rounded-none border pointer-events-auto"
                  >
                    <div className="flex justify-between items-center mb-4">
                      <h3 className="text-lg font-semibold text-foreground">Confirm Change</h3>
                      <button 
                        onClick={() => {
                          setShowEmailPasswordPrompt(false)
                          setEmailConfirmPassword('')
                          setLoadingProfile(false)
                        }}
                        className="text-neutral-400 hover:text-white"
                      >
                        <XIcon className="w-5 h-5" />
                      </button>
                    </div>
                    
                    <p className="text-sm text-muted-foreground mb-4">
                      {emailChange
                        ? <>Enter your password to send a confirmation link to <span className="font-medium text-foreground">{email}</span>. Your address changes only after you open it.</>
                        : <>Please enter your password to confirm changing your email to <span className="font-medium text-foreground">{email}</span>.</>}
                    </p>

                    <form onSubmit={handleUpdateProfile} className="space-y-4">
                      <PasswordInput
                        label="Password"
                        value={emailConfirmPassword}
                        onChange={(e) => setEmailConfirmPassword(e.target.value)}
                        placeholder="Enter your password"
                        required
                        className="mb-2"
                      />
                      
                      <div className="flex gap-3">
                         <button
                          type="button"
                          onClick={() => {
                            setShowEmailPasswordPrompt(false)
                            setEmailConfirmPassword('')
                            setLoadingProfile(false)
                          }}
                          className="flex-1 px-4 py-2 text-sm font-medium text-foreground/70 hover:bg-neutral-800 rounded-none transition-colors"
                        >
                          Cancel
                        </button>
                        <Button
                          type="submit"
                          disabled={!emailConfirmPassword || loadingProfile}
                          isLoading={loadingProfile}
                          className="flex-1"
                        >
                          Confirm
                        </Button>
                      </div>
                    </form>
                  </motion.div>
                </motion.div>
              )}
            </AnimatePresence>

            {/* Account Deletion Modal - fixed so it centers in viewport when tab is scrolled */}
            <AnimatePresence>
              {showDeletePrompt && (
                <motion.div
                  initial={{ opacity: 0 }}
                  animate={{ opacity: 1 }}
                  exit={{ opacity: 0 }}
                  className="fixed inset-0 z-50 flex items-center justify-center bg-neutral-900/90 p-4 pointer-events-none"
                >
                  <motion.div
                    initial={{ scale: 0.95, opacity: 0 }}
                    animate={{ scale: 1, opacity: 1 }}
                    exit={{ scale: 0.95, opacity: 0 }}
                    className="facet-glass w-full max-w-sm p-6 rounded-none border border-red-900 pointer-events-auto"
                  >
                    <div className="flex justify-between items-center mb-4">
                      <h3 className="text-lg font-semibold text-red-500">Delete Account?</h3>
                      <button 
                        onClick={() => {
                          setShowDeletePrompt(false)
                          setDeletePassword('')
                          setDeleteConfirmText('')
                          setDeleteError(null)
                        }}
                        className="text-neutral-400 hover:text-white"
                      >
                        <XIcon className="w-5 h-5" />
                      </button>
                    </div>
                    
                    <p className="text-sm text-muted-foreground mb-4">
                      This action is <span className="font-bold">irreversible</span>. All your data will be permanently deleted.
                    </p>

                    {deleteError && (
                      <div className="mb-4 p-3 bg-red-900/10 border border-red-900/20 rounded-none text-xs text-red-400">
                        {deleteError}
                      </div>
                    )}

                    <form onSubmit={handleDeleteAccount} className="space-y-4">
                      <div>
                        <label className="block text-xs font-medium text-foreground/70 mb-1">
                          Type <span className="font-mono font-bold text-red-400">DELETE</span> to confirm
                        </label>
                        <input
                          type="text"
                          value={deleteConfirmText}
                          onChange={(e) => setDeleteConfirmText(e.target.value)}
                          placeholder="DELETE"
                          autoComplete="off"
                          className="w-full px-3 py-2 text-sm border border-border rounded-none bg-neutral-800 [--field-fill:rgb(38_38_38)] text-foreground placeholder-neutral-400 outline-none focus-visible:border-red-500"
                        />
                      </div>
                      <PasswordInput
                        label="Verify Password"
                        value={deletePassword}
                        onChange={(e) => setDeletePassword(e.target.value)}
                        placeholder="Enter your password"
                        required
                        className="mb-2"
                      />

                      <div className="flex gap-3">
                         <button
                          type="button"
                          onClick={() => {
                            setShowDeletePrompt(false)
                            setDeletePassword('')
                            setDeleteConfirmText('')
                            setDeleteError(null)
                          }}
                          className="flex-1 px-4 py-2 text-sm font-medium text-foreground/70 hover:bg-neutral-800 rounded-none transition-colors"
                        >
                          Cancel
                        </button>
                        <button
                          type="submit"
                          disabled={!deletePassword || deleteConfirmText !== 'DELETE' || loadingDelete}
                          className="flex-1 px-4 py-2 text-sm font-medium text-white bg-red-600 hover:bg-red-700 rounded-none transition-colors disabled:opacity-50"
                        >
                          {loadingDelete ? 'Deleting...' : 'Delete Forever'}
                        </button>
                      </div>
                    </form>
                  </motion.div>
                </motion.div>
              )}
            </AnimatePresence>

            {/* Disable 2FA Password Modal - fixed so it centers in viewport when Security tab is scrolled */}
            <AnimatePresence>
              {showDisable2FAPrompt && (
                <motion.div
                  initial={{ opacity: 0 }}
                  animate={{ opacity: 1 }}
                  exit={{ opacity: 0 }}
                  className="fixed inset-0 z-50 flex items-center justify-center bg-neutral-900/90 p-4 pointer-events-none"
                >
                  <motion.div
                    initial={{ scale: 0.95, opacity: 0 }}
                    animate={{ scale: 1, opacity: 1 }}
                    exit={{ scale: 0.95, opacity: 0 }}
                    className="facet-glass w-full max-w-sm p-6 rounded-none border pointer-events-auto"
                  >
                    <div className="flex justify-between items-center mb-4">
                      <h3 className="text-lg font-semibold text-foreground">Disable 2FA</h3>
                      <button
                        onClick={() => {
                          setShowDisable2FAPrompt(false)
                          setDisable2FAPassword('')
                          setDisable2FACode('')
                          setDisable2FAUseRecovery(false)
                        }}
                        className="text-neutral-400 hover:text-white"
                      >
                        <XIcon className="w-5 h-5" />
                      </button>
                    </div>

                    <p className="text-sm text-muted-foreground mb-4">
                      Enter your password and a 2FA code to confirm you want to disable two-factor authentication.
                    </p>

                    <form onSubmit={handleDisable2FA} className="space-y-4">
                      <PasswordInput
                        label="Password"
                        value={disable2FAPassword}
                        onChange={(e) => setDisable2FAPassword(e.target.value)}
                        placeholder="Enter your password"
                        required
                      />

                      <div>
                        <label className="block text-sm font-medium text-foreground/70 mb-1">
                          {disable2FAUseRecovery ? 'Recovery Code' : '2FA Code'}
                        </label>
                        <input
                          type="text"
                          value={disable2FACode}
                          onChange={(e) => setDisable2FACode(e.target.value)}
                          placeholder={disable2FAUseRecovery ? 'xxxx-xxxx' : '6-digit code'}
                          required
                          autoComplete="one-time-code"
                          className="w-full px-3 py-2 text-sm rounded-none border border-border bg-neutral-800 [--field-fill:rgb(38_38_38)] text-foreground outline-none focus-visible:border-brand-orange"
                        />
                        <button
                          type="button"
                          onClick={() => {
                            setDisable2FAUseRecovery(!disable2FAUseRecovery)
                            setDisable2FACode('')
                          }}
                          className="mt-1 text-xs text-brand-orange hover:underline"
                        >
                          {disable2FAUseRecovery ? 'Use authenticator code instead' : 'Use a recovery code instead'}
                        </button>
                      </div>

                      <div className="flex gap-3">
                        <button
                          type="button"
                          onClick={() => {
                            setShowDisable2FAPrompt(false)
                            setDisable2FAPassword('')
                            setDisable2FACode('')
                            setDisable2FAUseRecovery(false)
                          }}
                          className="flex-1 px-4 py-2 text-sm font-medium text-foreground/70 hover:bg-neutral-800 rounded-none transition-colors"
                        >
                          Cancel
                        </button>
                        <Button
                          type="submit"
                          disabled={!disable2FAPassword || !disable2FACode || loading2FA}
                          isLoading={loading2FA}
                          className="flex-1"
                        >
                          Disable 2FA
                        </Button>
                      </div>
                    </form>
                  </motion.div>
                </motion.div>
              )}
            </AnimatePresence>

            {/* Recovery Codes Modal - fixed so it centers in viewport when Security tab content is scrolled */}
            <AnimatePresence>
                {showRecoveryCodes && (
                    <motion.div
                        initial={{ opacity: 0 }}
                        animate={{ opacity: 1 }}
                        exit={{ opacity: 0 }}
                        className="fixed inset-0 z-50 flex items-center justify-center bg-neutral-900/90 p-4 pointer-events-none"
                    >
                        <motion.div
                            initial={{ scale: 0.95, opacity: 0 }}
                            animate={{ scale: 1, opacity: 1 }}
                            exit={{ scale: 0.95, opacity: 0 }}
                            className="facet-glass w-full max-w-lg p-6 rounded-none border pointer-events-auto"
                        >
                            <div className="flex justify-between items-center mb-4">
                                <h3 className="text-lg font-semibold text-foreground">Recovery codes</h3>
                                <button 
                                    onClick={() => setShowRecoveryCodes(false)}
                                    className="text-neutral-400 hover:text-white"
                                >
                                    <XIcon className="w-5 h-5" />
                                </button>
                            </div>
                            
                            <div className="p-4 bg-yellow-900/20 border border-yellow-900/30 rounded-none mb-4">
                                <p className="text-sm text-yellow-200 font-medium flex items-center gap-2">
                                    <AlertTriangleIcon className="w-4 h-4" />
                                    Save these codes securely!
                                </p>
                                <p className="text-sm text-yellow-300 mt-1">
                                    They are the only way to access your account if you lose your device. We cannot display them again.
                                </p>
                            </div>

                            <div className="grid grid-cols-2 gap-3 mb-6 p-4 bg-neutral-800 rounded-none font-mono text-center text-foreground tracking-wider">
                                {recoveryCodes.map(code => (
                                    <div key={code}>{code}</div>
                                ))}
                            </div>

                            <div className="flex flex-wrap gap-3">
                                <button
                                    type="button"
                                    onClick={copyCodes}
                                    className="flex-1 min-w-[120px] px-4 py-2 flex items-center justify-center gap-2 bg-neutral-800 border border-border text-foreground rounded-none font-medium hover:bg-neutral-700 transition-colors"
                                >
                                    <CopyIcon className="w-4 h-4" />
                                    Copy
                                </button>
                                <button
                                    type="button"
                                    onClick={downloadCodes}
                                    className="flex-1 min-w-[120px] px-4 py-2 flex items-center justify-center gap-2 bg-neutral-800 border border-border text-foreground rounded-none font-medium hover:bg-neutral-700 transition-colors"
                                >
                                    <DownloadIcon className="w-4 h-4" />
                                    Download
                                </button>
                                <button
                                    type="button"
                                    onClick={() => setShowRecoveryCodes(false)}
                                    className="flex-1 min-w-[120px] px-4 py-2 bg-foreground text-background rounded-none font-medium hover:bg-foreground/90 transition-colors"
                                >
                                    I've Saved Them
                                </button>
                            </div>
                        </motion.div>
                    </motion.div>
                )}
            </AnimatePresence>

             {/* Regenerate Confirm Modal - fixed so it centers in viewport when tab is scrolled */}
             <AnimatePresence>
              {showRegenerateConfirm && (
                <motion.div
                  initial={{ opacity: 0 }}
                  animate={{ opacity: 1 }}
                  exit={{ opacity: 0 }}
                  className="fixed inset-0 z-50 flex items-center justify-center bg-neutral-900/90 p-4 pointer-events-none"
                >
                  <motion.div
                    initial={{ scale: 0.95, opacity: 0 }}
                    animate={{ scale: 1, opacity: 1 }}
                    exit={{ scale: 0.95, opacity: 0 }}
                    className="facet-glass w-full max-w-sm p-6 rounded-none border pointer-events-auto"
                  >
                    <div className="flex justify-between items-center mb-4">
                      <h3 className="text-lg font-semibold text-foreground">Regenerate Codes?</h3>
                      <button 
                        onClick={() => setShowRegenerateConfirm(false)}
                        className="text-neutral-400 hover:text-white"
                      >
                        <XIcon className="w-5 h-5" />
                      </button>
                    </div>
                    
                    <p className="text-sm text-muted-foreground mb-4">
                      This will <span className="font-bold text-red-400">invalidate all existing codes</span>. Enter your password and a 2FA code to continue.
                    </p>

                    <form onSubmit={handleRegenerateCodes} className="space-y-4">
                      <PasswordInput
                        value={regeneratePassword}
                        onChange={(e) => setRegeneratePassword(e.target.value)}
                        placeholder="Your password"
                        required
                        disabled={loading2FA}
                      />
                      <div>
                        <label className="block text-sm font-medium text-foreground/70 mb-1">
                          2FA Code
                        </label>
                        <input
                          type="text"
                          value={regenerateCode}
                          onChange={(e) => setRegenerateCode(e.target.value.replace(/\D/g, '').slice(0, 6))}
                          placeholder="6-digit code"
                          required
                          autoComplete="one-time-code"
                          disabled={loading2FA}
                          className="w-full px-3 py-2 text-sm rounded-none border border-border bg-neutral-800 [--field-fill:rgb(38_38_38)] text-foreground outline-none focus-visible:border-brand-orange"
                        />
                      </div>
                      <div className="flex gap-3">
                        <button
                          type="button"
                          onClick={() => { setShowRegenerateConfirm(false); setRegeneratePassword(''); setRegenerateCode('') }}
                          className="flex-1 px-4 py-2 text-sm font-medium text-foreground/70 hover:bg-neutral-800 rounded-none transition-colors"
                        >
                          Cancel
                        </button>
                        <Button
                          type="submit"
                          disabled={!regeneratePassword || regenerateCode.length !== 6 || loading2FA}
                          isLoading={loading2FA}
                          className="flex-1"
                        >
                          Regenerate
                        </Button>
                      </div>
                    </form>
                  </motion.div>
                </motion.div>
              )}
            </AnimatePresence>
    </>
  )

  if (hideNav) {
    if (borderless) {
      return <>{contentPanel}</>
    }
    return (
      <div className="bg-card rounded-none border border-border p-6 md:p-8">
        {contentPanel}
      </div>
    )
  }

  return (
    <div className="space-y-8">
      <div>
        <h1 className="text-3xl font-bold text-foreground">Settings</h1>
        <p className="mt-2 text-muted-foreground">
          Manage your account settings and preferences.
        </p>
      </div>

      <div className="flex flex-col md:flex-row gap-8">
        {/* Sidebar Navigation */}
        <nav className="w-full md:w-64 flex-shrink-0 space-y-1">
          <button
            onClick={() => handleTabChange('profile')}
            className={`w-full flex items-center gap-3 px-4 py-3 text-sm font-medium rounded-none transition-all duration-200 ${
              currentTab === 'profile'
                ? 'bg-brand-orange/10 text-brand-orange'
                : 'text-muted-foreground hover:bg-neutral-800'
            }`}
          >
            <UserIcon className="w-5 h-5" />
            Profile
          </button>
          <button
            onClick={() => handleTabChange('security')}
            className={`w-full flex items-center gap-3 px-4 py-3 text-sm font-medium rounded-none transition-all duration-200 ${
              currentTab === 'security'
                ? 'bg-brand-orange/10 text-brand-orange'
                : 'text-muted-foreground hover:bg-neutral-800'
            }`}
          >
            <LockClosedIcon className="w-5 h-5" />
            Security
          </button>
          <button
            onClick={() => handleTabChange('preferences')}
            className={`w-full flex items-center gap-3 px-4 py-3 text-sm font-medium rounded-none transition-all duration-200 ${
              currentTab === 'preferences'
                ? 'bg-brand-orange/10 text-brand-orange'
                : 'text-muted-foreground hover:bg-neutral-800'
            }`}
          >
            <SettingsIcon className="w-5 h-5" />
            Preferences
          </button>
        </nav>

        {/* Content Area */}
        <div className="flex-1 relative">
          <motion.div
            key={currentTab}
            initial={{ opacity: 0, x: 20 }}
            animate={{ opacity: 1, x: 0 }}
            transition={{ duration: 0.2 }}
            className="bg-card rounded-none border border-border p-6 md:p-8"
          >
            {contentPanel}
          </motion.div>
        </div>
      </div>
    </div>
  )
}
