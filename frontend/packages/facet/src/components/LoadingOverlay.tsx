"use client";

import { useEffect, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Spinner } from "./Spinner";

export interface LoadingOverlayProps {
  logoSrc?: string;
  title?: ReactNode;
  portal?: boolean;
}

export function LoadingOverlay({
  logoSrc = "/ciphera_icon_no_margins.png",
  title = "Ciphera",
  portal = true,
}: LoadingOverlayProps) {
  const [mounted, setMounted] = useState(false);
  useEffect(() => setMounted(true), []);

  const content = (
    <div className="fixed inset-0 z-[9999] flex flex-col items-center justify-center gap-6 bg-neutral-950">
      <div className="flex items-center gap-3">
        {/* eslint-disable-next-line @next/next/no-img-element */}
        <img src={logoSrc} alt="" width={32} height={32} />
        <span className="text-lg font-semibold text-foreground">{title}</span>
      </div>
      <Spinner size="lg" />
    </div>
  );

  if (!portal) return content;
  if (!mounted) return null;
  return createPortal(content, document.body);
}
