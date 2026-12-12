'use client'

import { useEffect, useRef, useState } from 'react'
import { Play, ArrowsClockwise } from '@phosphor-icons/react'
import type { AudioChallengeResponse, VerifyPayload } from './types'

interface AudioChallengeProps {
  challenge: AudioChallengeResponse
  onSolve: (payload: VerifyPayload) => void
  disabled?: boolean
}

export default function AudioChallenge({ challenge, onSolve, disabled }: AudioChallengeProps) {
  const [answer, setAnswer] = useState('')
  const [playing, setPlaying] = useState(false)
  const [played, setPlayed] = useState(false)
  const ctxRef = useRef<AudioContext | null>(null)
  const bufferRef = useRef<AudioBuffer | null>(null)
  const sourceRef = useRef<AudioBufferSourceNode | null>(null)

  useEffect(() => {
    try {
      const binary = atob(challenge.audio)
      const bytes = new Uint8Array(binary.length)
      for (let i = 0; i < binary.length; i++) {
        bytes[i] = binary.charCodeAt(i)
      }

      const ctx = new AudioContext()
      ctxRef.current = ctx
      ctx.decodeAudioData(bytes.buffer.slice(0)).then((buf) => {
        bufferRef.current = buf
      }).catch(() => {
        // Audio decode failure
      })
    } catch {
      // AudioContext not available
    }

    return () => {
      sourceRef.current?.stop()
      ctxRef.current?.close()
    }
  }, [challenge.audio])

  const playAudio = () => {
    const ctx = ctxRef.current
    const buffer = bufferRef.current
    if (!ctx || !buffer || disabled) return

    // Stop previous playback
    sourceRef.current?.stop()

    // Resume context if suspended (browser autoplay policy)
    if (ctx.state === 'suspended') ctx.resume()

    const source = ctx.createBufferSource()
    source.buffer = buffer
    source.connect(ctx.destination)
    source.onended = () => setPlaying(false)
    source.start()
    sourceRef.current = source
    setPlaying(true)
    setPlayed(true)
  }

  const handleSubmit = () => {
    if (answer.length !== 6 || disabled) return
    onSolve({
      type: 'audio',
      answer,
      timestamp: challenge.timestamp,
      signature: challenge.signature,
    })
  }

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter') handleSubmit()
  }

  return (
    <div className="flex flex-col items-center gap-3">
      <p className="text-xs text-muted-foreground">
        Listen and type the 6 digits you hear
      </p>
      <div className="flex items-center gap-2">
        <button
          type="button"
          onClick={playAudio}
          disabled={disabled || playing}
          className="flex items-center gap-2 h-9 px-4 rounded-none border border-border text-sm font-medium text-foreground transition-colors duration-200 hover:bg-muted disabled:opacity-50"
          aria-label={played ? 'Replay audio challenge' : 'Play audio challenge'}
        >
          {playing ? (
            <div className="w-4 h-4 flex items-center justify-center gap-[2px]">
              <span className="w-[3px] h-3 bg-brand-orange rounded-none animate-pulse" />
              <span className="w-[3px] h-4 bg-brand-orange rounded-none animate-pulse [animation-delay:150ms]" />
              <span className="w-[3px] h-2.5 bg-brand-orange rounded-none animate-pulse [animation-delay:300ms]" />
            </div>
          ) : (
            <Play size={16} weight="fill" />
          )}
          {playing ? 'Playing...' : played ? 'Replay' : 'Play Audio'}
        </button>
        {played && !playing && (
          <button
            type="button"
            onClick={playAudio}
            disabled={disabled}
            className="h-9 w-9 flex items-center justify-center rounded-none border border-border text-muted-foreground transition-colors duration-200 hover:text-foreground hover:bg-muted disabled:opacity-50"
            aria-label="Replay audio"
          >
            <ArrowsClockwise size={16} />
          </button>
        )}
      </div>
      <div className="flex gap-2 w-full">
        <input
          type="text"
          inputMode="numeric"
          pattern="[0-9]*"
          value={answer}
          onChange={(e) => setAnswer(e.target.value.replace(/\D/g, '').slice(0, 6))}
          onKeyDown={handleKeyDown}
          placeholder="000000"
          maxLength={6}
          disabled={disabled}
          className="flex-1 h-9 rounded-none border border-border bg-transparent px-3 text-sm text-center tracking-[0.3em] font-mono text-foreground outline-none transition-colors duration-200 placeholder:text-muted-foreground focus-visible:border-brand-orange disabled:opacity-50"
          aria-label="Audio captcha answer"
        />
        <button
          type="button"
          onClick={handleSubmit}
          disabled={answer.length !== 6 || disabled}
          className="h-9 px-4 rounded-none bg-brand-orange text-white text-sm font-medium transition-colors duration-200 hover:bg-brand-orange-hover disabled:opacity-50 disabled:pointer-events-none"
        >
          Go
        </button>
      </div>
    </div>
  )
}
