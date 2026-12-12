'use client'

import { useState } from 'react'
import type { VisualChallengeResponse, VerifyPayload } from './types'

interface VisualChallengeProps {
  challenge: VisualChallengeResponse
  onSolve: (payload: VerifyPayload) => void
  apiUrl: string
  disabled?: boolean
}

export default function VisualChallenge({ challenge, onSolve, apiUrl, disabled }: VisualChallengeProps) {
  const [solution, setSolution] = useState('')

  const handleSubmit = () => {
    if (solution.length === 0 || disabled) return
    onSolve({ type: 'visual', id: challenge.id, solution })
  }

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter') handleSubmit()
  }

  return (
    <div className="flex flex-col items-center gap-3">
      <p className="text-xs text-muted-foreground">
        Type the characters shown below
      </p>
      <img
        src={`${apiUrl}/image/${challenge.id}.png`}
        alt="Type the characters shown in this image"
        className="rounded-none border border-border"
        width={240}
        height={80}
        draggable={false}
      />
      <div className="flex gap-2 w-full">
        <input
          type="text"
          value={solution}
          onChange={(e) => setSolution(e.target.value)}
          onKeyDown={handleKeyDown}
          placeholder="Enter code"
          maxLength={6}
          autoComplete="off"
          autoCorrect="off"
          spellCheck={false}
          disabled={disabled}
          className="flex-1 h-9 rounded-none border border-border bg-transparent px-3 text-sm text-center tracking-[0.2em] font-mono text-foreground outline-none transition-colors duration-200 placeholder:text-muted-foreground focus-visible:border-brand-orange disabled:opacity-50"
          aria-label="Captcha solution"
        />
        <button
          type="button"
          onClick={handleSubmit}
          disabled={solution.length === 0 || disabled}
          className="h-9 px-4 rounded-none bg-brand-orange text-white text-sm font-medium transition-colors duration-200 hover:bg-brand-orange-hover disabled:opacity-50 disabled:pointer-events-none"
        >
          Go
        </button>
      </div>
    </div>
  )
}
