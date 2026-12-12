'use client'

import { motion, AnimatePresence } from 'framer-motion'
import { AlertTriangleIcon } from '../icons'

interface SessionExpiryWarningProps {
  /** Whether to show the expired session modal */
  show: boolean
  /** Called when user clicks "Sign in again" */
  onSignIn?: () => void

  // Legacy props — mapped internally for backward compatibility
  /** @deprecated Use `show` instead */
  isAuthenticated?: boolean
  /** @deprecated Use `onSignIn` instead */
  onExpired?: () => void
  /** @deprecated Orchestration moved to app layer — use useSessionRefresh hook */
  onRefreshToken?: () => Promise<boolean>
  /** @deprecated Orchestration moved to app layer */
  sessionDurationMinutes?: number
  /** @deprecated Orchestration moved to app layer */
  warningMinutes?: number
  /** @deprecated Orchestration moved to app layer */
  onExtendSession?: () => void
}

export default function SessionExpiryWarning({
  show,
  onSignIn,
  onExpired,
}: SessionExpiryWarningProps) {
  const handleClick = onSignIn ?? onExpired

  return (
    <AnimatePresence>
      {show && (
        <motion.div
          initial={{ opacity: 0 }}
          animate={{ opacity: 1 }}
          exit={{ opacity: 0 }}
          className="fixed inset-0 z-50 flex items-center justify-center bg-neutral-950/90 p-4"
        >
          <motion.div
            initial={{ scale: 0.95, opacity: 0 }}
            animate={{ scale: 1, opacity: 1 }}
            exit={{ scale: 0.95, opacity: 0 }}
            className="facet-glass w-full max-w-sm p-6 rounded-none border"
          >
            <div className="flex flex-col items-center text-center">
              <div className="w-12 h-12 rounded-none bg-destructive/10 flex items-center justify-center mb-4">
                <AlertTriangleIcon className="w-6 h-6 text-destructive" />
              </div>
              <h3 className="text-lg font-semibold text-foreground mb-2">
                Session expired
              </h3>
              <p className="text-sm text-muted-foreground mb-6">
                Your session has expired. Please sign in again to continue.
              </p>
              <button
                onClick={() => handleClick?.()}
                className="w-full px-4 py-2.5 bg-brand-orange hover:bg-brand-orange-hover text-white text-sm font-medium rounded-none transition-colors"
              >
                Sign in again
              </button>
            </div>
          </motion.div>
        </motion.div>
      )}
    </AnimatePresence>
  )
}
