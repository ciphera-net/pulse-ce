"use client";

import { useMemo } from "react";

const COMMON_PATTERNS = [
  /^(.)\1+$/,
  /^(012|123|234|345|456|567|678|789|890)+$/,
  /^(abc|bcd|cde|def|efg|fgh|ghi|hij|ijk|jkl|klm|lmn|mno|nop|opq|pqr|qrs|rst|stu|tuv|uvw|vwx|wxy|xyz)+$/i,
  /password/i,
  /qwerty/i,
  /letmein/i,
];

export type StrengthLevel = "weak" | "fair" | "good" | "strong";

interface ScoreResult {
  score: number;
  level: StrengthLevel;
  label: string;
}

function computeStrength(password: string): ScoreResult {
  if (!password) return { score: 0, level: "weak", label: "" };
  let score = 0;
  if (password.length >= 12) score++;
  if (password.length >= 16) score++;
  if (password.length >= 24) score++;
  if (/[a-z]/.test(password)) score++;
  if (/[A-Z]/.test(password)) score++;
  if (/\d/.test(password)) score++;
  if (/[^a-zA-Z0-9]/.test(password)) score++;
  for (const pattern of COMMON_PATTERNS) {
    if (pattern.test(password)) {
      score = Math.max(0, score - 2);
      break;
    }
  }
  if (password.length < 8) score = Math.min(score, 1);
  if (score <= 1) return { score, level: "weak", label: "Weak" };
  if (score <= 3) return { score, level: "fair", label: "Fair" };
  if (score <= 5) return { score, level: "good", label: "Good" };
  return { score, level: "strong", label: "Strong" };
}

// Facet status palette: weak=neg, fair=amber, good/strong=pos.
const BAR_COLORS: Record<StrengthLevel, string> = {
  weak: "bg-neg",
  fair: "bg-amber-500",
  good: "bg-pos",
  strong: "bg-pos",
};
const LABEL_COLORS: Record<StrengthLevel, string> = {
  weak: "text-neg",
  fair: "text-amber-500",
  good: "text-pos",
  strong: "text-pos",
};
const SEGMENT_COUNT = 4;

export default function PasswordStrengthBar({ password }: { password: string }) {
  const { level, label } = useMemo(() => computeStrength(password), [password]);
  if (!password) return null;

  const filledSegments =
    level === "weak" ? 1 : level === "fair" ? 2 : level === "good" ? 3 : 4;

  return (
    <div className="mt-2 space-y-1">
      <div className="flex gap-1">
        {Array.from({ length: SEGMENT_COUNT }).map((_, i) => (
          <div
            key={i}
            className={`h-1 flex-1 rounded-none transition-colors duration-200 ${
              i < filledSegments ? BAR_COLORS[level] : "bg-input"
            }`}
          />
        ))}
      </div>
      <p className={`text-xs font-medium ${LABEL_COLORS[level]}`}>{label}</p>
    </div>
  );
}
