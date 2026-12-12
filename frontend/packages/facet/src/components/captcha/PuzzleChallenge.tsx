'use client'

import { useRef, useState } from 'react'
import { motion } from 'framer-motion'
import type { PuzzleChallengeResponse, VerifyPayload } from './types'

const INITIAL_X = 8
const INITIAL_Y = 50

interface PuzzleChallengeProps {
  challenge: PuzzleChallengeResponse
  onSolve: (payload: VerifyPayload) => void
  disabled?: boolean
}

export default function PuzzleChallenge({ challenge, onSolve, disabled }: PuzzleChallengeProps) {
  const containerRef = useRef<HTMLDivElement>(null)
  const pieceRef = useRef<HTMLDivElement>(null)
  const [isDragging, setIsDragging] = useState(false)

  const handleDragEnd = () => {
    setIsDragging(false)
    if (!pieceRef.current || !containerRef.current) return

    const pieceRect = pieceRef.current.getBoundingClientRect()
    const containerRect = containerRef.current.getBoundingClientRect()

    const x = Math.round(pieceRect.left - containerRect.left)
    const y = Math.round(pieceRect.top - containerRect.top)

    onSolve({
      type: 'puzzle',
      x,
      y,
      timestamp: challenge.timestamp,
      signature: challenge.signature,
    })
  }

  return (
    <div className="flex flex-col items-center gap-2">
      <p className="text-xs text-muted-foreground">
        Drag the piece to complete the puzzle
      </p>
      <div
        ref={containerRef}
        className="relative w-[300px] h-[150px] rounded-none overflow-hidden border border-border select-none"
      >
        {/* Background SVG with hole */}
        <div
          className="absolute inset-0"
          dangerouslySetInnerHTML={{ __html: challenge.background_svg }}
        />

        {/* Draggable piece */}
        <motion.div
          ref={pieceRef}
          drag
          dragConstraints={containerRef}
          dragElastic={0}
          dragMomentum={false}
          onDragStart={() => setIsDragging(true)}
          onDragEnd={handleDragEnd}
          whileDrag={{ scale: 1.05 }}
          className={`absolute w-[50px] h-[50px] z-10 ${
            disabled
              ? 'pointer-events-none opacity-50'
              : isDragging
              ? 'cursor-grabbing'
              : 'cursor-grab'
          }`}
          style={{
            left: INITIAL_X,
            top: INITIAL_Y,
            touchAction: 'none',
            filter: isDragging
              ? 'drop-shadow(0 4px 12px rgba(0,0,0,0.4))'
              : 'drop-shadow(0 2px 6px rgba(0,0,0,0.3))',
          }}
        >
          <div
            className="w-full h-full rounded-none"
            dangerouslySetInnerHTML={{ __html: challenge.piece_svg }}
          />
        </motion.div>
      </div>
    </div>
  )
}
