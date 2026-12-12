"use client";

import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useState,
  type ReactNode,
} from "react";

export interface SidebarState {
  collapsed: boolean;
  toggle: () => void;
  expand: () => void;
  collapse: () => void;
}

const SidebarContext = createContext<SidebarState>({
  collapsed: true,
  toggle: () => {},
  expand: () => {},
  collapse: () => {},
});

export interface SidebarProviderProps {
  children: ReactNode;
  /** localStorage key holding the collapsed flag. Give each app its own. */
  storageKey?: string;
  /** Collapsed state before anything is stored, and during SSR. */
  defaultCollapsed?: boolean;
  /** Key that toggles the rail. Pass null to install no shortcut at all. */
  toggleKey?: string | null;
  /**
   * Return true to make the shortcut a no-op for as long as some other
   * interaction owns the rail — a product tour spotlighting it, for instance,
   * whose overlay only re-measures on resize/scroll and would be stranded by a
   * mid-run collapse.
   */
  suspendShortcut?: () => boolean;
}

export function SidebarProvider({
  children,
  storageKey = "facet_sidebar_collapsed",
  defaultCollapsed = true,
  toggleKey = "[",
  suspendShortcut,
}: SidebarProviderProps) {
  // Deliberately NOT seeded from localStorage: reading storage in the
  // initializer makes the hydration render disagree with the server's whenever
  // a preference is stored, and React responds by throwing away and re-rendering
  // the whole shell subtree. The stored value is adopted on mount instead.
  const [collapsed, setCollapsed] = useState(defaultCollapsed);

  useEffect(() => {
    let stored: string | null = null;
    try {
      stored = window.localStorage.getItem(storageKey);
    } catch {
      // Access itself throws under Safari's "block all cookies" and in a
      // sandboxed iframe. Reading in the initializer made that uncatchable and
      // took the entire shell down with it; here it degrades to "not remembered".
      return;
    }
    if (stored !== null) setCollapsed(stored !== "false");
  }, [storageKey]);

  const write = useCallback(
    (next: boolean) => {
      try {
        window.localStorage.setItem(storageKey, String(next));
      } catch {
        // Storage unavailable — the rail still toggles for this session, it
        // just will not be remembered.
      }
    },
    [storageKey],
  );

  const toggle = useCallback(() => {
    setCollapsed((prev) => {
      const next = !prev;
      write(next);
      return next;
    });
  }, [write]);

  const expand = useCallback(() => {
    setCollapsed(false);
    write(false);
  }, [write]);

  const collapse = useCallback(() => {
    setCollapsed(true);
    write(true);
  }, [write]);

  useEffect(() => {
    if (!toggleKey) return;
    const handler = (e: KeyboardEvent) => {
      const tag = (e.target as HTMLElement | null)?.tagName;
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;
      if ((e.target as HTMLElement | null)?.isContentEditable) return;
      if (suspendShortcut?.()) return;
      if (e.key === toggleKey && !e.metaKey && !e.ctrlKey && !e.altKey) {
        e.preventDefault();
        toggle();
      }
    };
    document.addEventListener("keydown", handler);
    return () => document.removeEventListener("keydown", handler);
  }, [toggle, toggleKey, suspendShortcut]);

  return (
    <SidebarContext.Provider value={{ collapsed, toggle, expand, collapse }}>
      {children}
    </SidebarContext.Provider>
  );
}

export function useSidebar(): SidebarState {
  return useContext(SidebarContext);
}
