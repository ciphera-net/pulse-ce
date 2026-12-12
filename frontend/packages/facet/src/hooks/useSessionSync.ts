'use client'

import { useEffect, useRef } from 'react'

export type SessionSyncMessage =
  | { type: 'LOGOUT' }
  | { type: 'LOGIN'; user: { id: string; email: string; display_name?: string } }
  | { type: 'REFRESH' }

interface UseSessionSyncOptions {
  onLogout?: () => void
  onLogin?: (user: { id: string; email: string; display_name?: string }) => void
  onRefresh?: () => void
}

export function useSessionSync({ onLogout, onLogin, onRefresh }: UseSessionSyncOptions) {
  const channelRef = useRef<BroadcastChannel | null>(null)

  useEffect(() => {
    if (typeof window === 'undefined' || !('BroadcastChannel' in window)) {
      return
    }

    const channel = new BroadcastChannel('ciphera_session')
    channelRef.current = channel

    channel.onmessage = (event: MessageEvent) => {
      const data = event.data

      if (!data || typeof data !== 'object' || typeof data.type !== 'string') return

      switch (data.type) {
        case 'LOGOUT':
          onLogout?.()
          break
        case 'LOGIN':
          if (data.user && typeof data.user.id === 'string' && typeof data.user.email === 'string') {
            onLogin?.(data.user)
          }
          break
        case 'REFRESH':
          onRefresh?.()
          break
      }
    }

    return () => {
      channel.close()
      channelRef.current = null
    }
  }, [onLogout, onLogin, onRefresh])

  const broadcast = (message: SessionSyncMessage) => {
    channelRef.current?.postMessage(message)
  }

  return { broadcast }
}
