export interface PowChallengeResponse {
  type: 'pow'
  seed: string
  difficulty: number
  timestamp: string
  signature: string
}

export interface PuzzleChallengeResponse {
  type: 'puzzle'
  background_svg: string
  piece_svg: string
  timestamp: string
  signature: string
}

export interface VisualChallengeResponse {
  type: 'visual'
  id: string
  image_url: string
}

export interface AudioChallengeResponse {
  type: 'audio'
  audio: string
  timestamp: string
  signature: string
}

export type ChallengeResponse =
  | PowChallengeResponse
  | PuzzleChallengeResponse
  | VisualChallengeResponse
  | AudioChallengeResponse

export interface VerifyPayload {
  type: string
  action?: string
  // PoW
  seed?: string
  nonce?: string
  difficulty?: number
  timestamp?: string
  signature?: string
  // Visual
  id?: string
  solution?: string
  // Puzzle
  x?: number
  y?: number
  // Audio
  answer?: string
}
