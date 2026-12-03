"use client";

import { useEffect, useRef, useState } from "react";
import { API_BASE_URL, api } from "./api";

type StockMode = "sse" | "polling" | "offline";

export function useLiveStock() {
  const [stock, setStock] = useState<Record<string, number>>({});
  const [mode, setMode] = useState<StockMode>("offline");
  const failures = useRef(0);
  const pollTimer = useRef<ReturnType<typeof setInterval> | null>(null);

  useEffect(() => {
    let stopped = false;
    let source: EventSource | null = null;
    let reconnect: ReturnType<typeof setTimeout> | null = null;

    const poll = async () => {
      try {
        const result = await api.products();
        if (stopped) return;
        const next: Record<string, number> = {};
        result.data.products.forEach((product) => { next[product.product_id] = product.available; });
        setStock(next);
        setMode("polling");
      } catch {
        if (!stopped) setMode("offline");
      }
    };

    const startPolling = () => {
      if (pollTimer.current) return;
      void poll();
      pollTimer.current = setInterval(() => { void poll(); }, 1000);
    };

    const connect = () => {
      if (stopped) return;
      source = new EventSource(`${API_BASE_URL}/api/v1/stream/stock`);
      source.addEventListener("stock", (event) => {
        try {
          const parsed = JSON.parse((event as MessageEvent).data) as { stock: Record<string, number> };
          setStock(parsed.stock || {});
          failures.current = 0;
          setMode("sse");
        } catch { /* ignore malformed heartbeat */ }
      });
      source.onopen = () => { failures.current = 0; setMode("sse"); };
      source.onerror = () => {
        source?.close();
        source = null;
        failures.current += 1;
        if (failures.current >= 3) startPolling();
        if (!stopped) {
          reconnect = setTimeout(connect, Math.min(10000, 1000 * failures.current));
        }
      };
    };

    connect();
    return () => {
      stopped = true;
      source?.close();
      if (reconnect) clearTimeout(reconnect);
      if (pollTimer.current) clearInterval(pollTimer.current);
      pollTimer.current = null;
    };
  }, []);

  return { stock, mode };
}
