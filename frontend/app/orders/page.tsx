"use client";

import Link from "next/link";
import { useCallback, useEffect, useState } from "react";
import { api, ApiError } from "@/lib/api";
import { formatDate, formatMoney } from "@/lib/format";
import type { Order } from "@/lib/types";

const badge: Record<Order["status"], string> = { PENDING: "bg-amber-100 text-amber-700", COMPLETED: "bg-emerald-100 text-emerald-700", EXPIRED: "bg-slate-200 text-slate-600", FAILED: "bg-rose-100 text-rose-700" };
export default function OrdersPage() {
  const [orders, setOrders] = useState<Order[]>([]); const [loading, setLoading] = useState(true); const [error, setError] = useState("");
  const load = useCallback(async () => { setLoading(true); try { setOrders((await api.orders()).data.orders); setError(""); } catch (err) { setError(err instanceof ApiError ? err.message : "Unable to load orders"); } finally { setLoading(false); } }, []);
  useEffect(() => { const timer = setTimeout(() => { void load(); }, 0); return () => clearTimeout(timer); }, [load]);
  return <section className="space-y-6"><div className="flex items-end justify-between"><div><p className="text-sm font-bold uppercase tracking-[0.2em] text-indigo-600">Account</p><h1 className="mt-2 text-4xl font-black">My orders</h1></div><button type="button" onClick={() => void load()} className="rounded-lg border border-slate-200 px-3 py-2 text-sm font-semibold hover:bg-slate-100 dark:border-slate-800 dark:hover:bg-slate-800">Refresh</button></div>{error && <div role="alert" className="rounded-xl bg-rose-50 p-4 text-sm text-rose-700 dark:bg-rose-950/30">{error}</div>}{loading ? <div className="h-32 animate-pulse rounded-2xl bg-slate-200 dark:bg-slate-800" /> : orders.length === 0 ? <div className="rounded-2xl border border-dashed border-slate-300 p-12 text-center text-slate-500">No orders yet. <Link href="/" className="font-semibold text-indigo-600">Browse the catalog</Link></div> : <div className="overflow-hidden rounded-2xl border border-slate-200 bg-white dark:border-slate-800 dark:bg-slate-900"><div className="divide-y divide-slate-100 dark:divide-slate-800">{orders.map((order) => <div key={order.order_id} className="flex flex-col gap-4 p-5 sm:flex-row sm:items-center sm:justify-between"><div><div className="flex flex-wrap items-center gap-2"><span className={`rounded-full px-2.5 py-1 text-xs font-bold ${badge[order.status]}`}>{order.status}</span><span className="font-mono text-xs text-slate-500">{order.order_id}</span></div><p className="mt-2 text-sm text-slate-600 dark:text-slate-400">Updated {formatDate(order.updated_at)}</p></div><div className="flex items-center justify-between gap-5 sm:justify-end"><span className="font-bold">{formatMoney(order.amount_minor, order.currency)}</span>{order.status === "PENDING" && <Link href={`/checkout/${order.order_id}`} className="rounded-lg bg-indigo-600 px-3 py-2 text-sm font-bold text-white hover:bg-indigo-700">Checkout</Link>}</div></div>)}</div></div>}</section>;
}

