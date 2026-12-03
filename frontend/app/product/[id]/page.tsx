"use client";

import Link from "next/link";
import { useParams } from "next/navigation";
import { useEffect, useMemo, useState } from "react";
import { api, ApiError } from "@/lib/api";
import { formatCountdown, formatMoney } from "@/lib/format";
import type { Product, Reservation } from "@/lib/types";

export default function ProductPage() {
  const params = useParams<{ id: string }>();
  const id = params.id;
  const [product, setProduct] = useState<Product | null>(null);
  const [reservation, setReservation] = useState<Reservation | null>(null);
  const [resultStatus, setResultStatus] = useState<number | null>(null);
  const [serverMs, setServerMs] = useState<number | null>(null);
  const [remaining, setRemaining] = useState(0);
  const [loading, setLoading] = useState(true);
  const [reserving, setReserving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!id) return;
    api.product(id).then((result) => setProduct(result.data)).catch((err) => setError(err instanceof ApiError ? err.message : "Product not found")).finally(() => setLoading(false));
  }, [id]);
  useEffect(() => {
    if (!reservation) return;
    const update = () => setRemaining(Math.max(0, Date.parse(reservation.expires_at) - Date.now()));
    update(); const timer = setInterval(update, 1000); return () => clearInterval(timer);
  }, [reservation]);

  const reserve = async () => {
    if (!id) return;
    setReserving(true); setError("");
    try {
      const result = await api.reserve(id, crypto.randomUUID());
      setReservation(result.data); setResultStatus(result.status); setServerMs(result.serverMs);
    } catch (err) {
      if (err instanceof ApiError) {
        const detail = err.status === 409 && err.code === "SOLD_OUT" ? "This product is sold out." : err.status === 409 && err.code === "ALREADY_PURCHASED" ? "You already have an active order for this product." : err.status === 429 ? `Too many requests. Try again in ${err.retryAfter ?? 1}s.` : err.status === 503 ? "The sale is temporarily unavailable. Please try again." : err.message;
        setError(detail);
      } else setError("Reservation failed. Please try again.");
    } finally { setReserving(false); }
  };

  const expired = remaining <= 0;
  const buttonLabel = useMemo(() => reserving ? "Reserving…" : product && product.available <= 0 ? "Sold out" : "Reserve for 10 minutes", [product, reserving]);
  if (loading) return <div className="mx-auto max-w-3xl animate-pulse space-y-4"><div className="h-48 rounded-2xl bg-slate-200 dark:bg-slate-800" /><div className="h-10 w-2/3 rounded bg-slate-200 dark:bg-slate-800" /></div>;
  if (!product) return <div className="rounded-2xl border border-rose-200 bg-rose-50 p-8 text-rose-700">{error || "Product not found."}</div>;

  return <section className="mx-auto max-w-4xl space-y-6"><Link href="/" className="text-sm font-semibold text-indigo-600 hover:underline">? Back to catalog</Link>
    <div className="overflow-hidden rounded-3xl border border-slate-200 bg-white shadow-sm dark:border-slate-800 dark:bg-slate-900"><div className="h-52 bg-gradient-to-br from-indigo-600 via-violet-600 to-fuchsia-500 p-8 text-white"><span className="rounded-full bg-white/15 px-3 py-1 text-xs font-bold tracking-widest">{product.sku}</span><div className="mt-8 text-6xl font-black opacity-20">{product.name.slice(0, 1)}</div></div><div className="p-6 sm:p-8"><div className="flex flex-col justify-between gap-4 sm:flex-row"><div><h1 className="text-3xl font-black">{product.name}</h1><p className="mt-3 max-w-2xl text-slate-600 dark:text-slate-400">{product.description || "A limited edition release from the FlashSale collection."}</p></div><div className="text-2xl font-black">{formatMoney(product.price_minor, product.currency)}</div></div>
      <div className="mt-8 flex items-center justify-between rounded-xl bg-slate-50 p-4 text-sm dark:bg-slate-800/60"><span className="font-semibold">Inventory</span><span>{product.available} of {product.initial_stock} available</span></div>
      {!reservation && <button type="button" disabled={reserving || product.available <= 0} onClick={() => void reserve()} className="mt-6 w-full rounded-xl bg-slate-950 px-5 py-4 font-bold text-white hover:bg-indigo-600 disabled:cursor-not-allowed disabled:opacity-50 dark:bg-white dark:text-slate-950">{buttonLabel}</button>}
      {error && <div role="alert" className="mt-4 rounded-xl border border-rose-200 bg-rose-50 p-4 text-sm text-rose-700 dark:border-rose-900 dark:bg-rose-950/30 dark:text-rose-300">{error}</div>}
      {reservation && <div className="mt-6 rounded-2xl border border-indigo-200 bg-indigo-50/60 p-5 dark:border-indigo-900 dark:bg-indigo-950/30"><div className="flex flex-wrap items-start justify-between gap-3"><div><p className="text-xs font-bold uppercase tracking-wider text-indigo-600">Reservation secured</p><p className="mt-1 font-mono text-sm">{reservation.order_id}</p></div><span className="rounded-full bg-indigo-600 px-3 py-1 text-xs font-bold text-white">{resultStatus === 200 || reservation.replayed ? "200 · Replayed" : "201 · Created"}</span></div><div className={`mt-5 text-4xl font-black ${expired ? "text-rose-600" : remaining < 60000 ? "text-rose-600" : "text-indigo-700 dark:text-indigo-300"}`}>{expired ? "Hold expired" : formatCountdown(remaining)}</div><p className="mt-1 text-sm text-slate-600 dark:text-slate-400">{expired ? "Reserve again to create a fresh hold." : "Time remaining on your hold"}{serverMs !== null && <span className="ml-2">· server {serverMs.toFixed(1)} ms</span>}</p>{!expired && <Link href={`/checkout/${reservation.order_id}`} className="mt-5 inline-flex rounded-xl bg-indigo-600 px-4 py-3 text-sm font-bold text-white hover:bg-indigo-700">Proceed to checkout ?</Link>}</div>}
    </div></div>
  </section>;
}

