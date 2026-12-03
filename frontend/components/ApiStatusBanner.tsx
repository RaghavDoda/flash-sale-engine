"use client";

import { useCallback, useEffect, useState } from "react";
import { API_BASE_URL } from "@/lib/api";

export function ApiStatusBanner() {
  const [reachable, setReachable] = useState<boolean | null>(null);
  const [checking, setChecking] = useState(false);
  const check = useCallback(async () => {
    setChecking(true);
    try {
      const response = await fetch(`${API_BASE_URL}/healthz`, { cache: "no-store" });
      setReachable(response.ok);
    } catch { setReachable(false); }
    finally { setChecking(false); }
  }, []);

  useEffect(() => {
    const initial = setTimeout(() => { void check(); }, 0);
    const timer = setInterval(() => { void check(); }, 5000);
    return () => { clearTimeout(initial); clearInterval(timer); };
  }, [check]);

  if (reachable !== false) return <div className="border-b border-emerald-500/20 bg-emerald-500/5 px-4 py-2 text-center text-xs text-emerald-700 dark:text-emerald-300">API connected · {API_BASE_URL}</div>;
  return <div role="alert" className="flex flex-wrap items-center justify-center gap-3 border-b border-rose-500/30 bg-rose-500/10 px-4 py-3 text-sm text-rose-700 dark:text-rose-300">
    <span>API unreachable at <strong>{API_BASE_URL}</strong> — start the local API with <code>task dev</code></span>
    <button type="button" onClick={() => void check()} disabled={checking} className="rounded-md border border-rose-400/50 px-3 py-1 text-xs font-semibold hover:bg-rose-500/10 disabled:opacity-50">{checking ? "Retrying…" : "Retry"}</button>
  </div>;
}

