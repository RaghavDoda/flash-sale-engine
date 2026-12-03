"use client";

import Link from "next/link";
import { useEffect, useState } from "react";
import { api, ApiError } from "@/lib/api";
import { formatMoney } from "@/lib/format";
import { useLiveStock } from "@/lib/useLiveStock";
import type { Product } from "@/lib/types";

export default function CatalogClient() {
  const [products, setProducts] = useState<Product[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const { stock, mode } = useLiveStock();

  const load = async () => {
    setLoading(true); setError("");
    try { setProducts((await api.products()).data.products); }
    catch (err) { setError(err instanceof ApiError ? err.message : "Unable to load catalog"); }
    finally { setLoading(false); }
  };
  useEffect(() => { const timer = setTimeout(() => { void load(); }, 0); return () => clearTimeout(timer); }, []);

  return <section className="space-y-8">
    <div className="flex flex-col justify-between gap-5 md:flex-row md:items-end">
      <div><p className="mb-2 text-sm font-bold uppercase tracking-[0.2em] text-indigo-600">Live inventory</p><h1 className="text-4xl font-black tracking-tight sm:text-5xl">The drop is live.</h1><p className="mt-3 max-w-xl text-slate-600 dark:text-slate-400">Reserve limited-run products in milliseconds. Your hold is yours for ten minutes while payment is completed.</p></div>
      <div className="flex items-center gap-2 rounded-full border border-slate-200 bg-white px-3 py-2 text-xs font-semibold shadow-sm dark:border-slate-800 dark:bg-slate-900"><span className={`h-2 w-2 rounded-full ${mode === "sse" ? "bg-emerald-500" : mode === "polling" ? "bg-amber-500" : "bg-rose-500"}`} /> Live stock: {mode.toUpperCase()}</div>
    </div>
    {error && <div role="alert" className="rounded-xl border border-rose-200 bg-rose-50 p-4 text-sm text-rose-700 dark:border-rose-900 dark:bg-rose-950/30 dark:text-rose-300">{error}<button onClick={() => void load()} className="ml-3 font-semibold underline">Retry</button></div>}
    {loading && <div className="grid gap-5 sm:grid-cols-2 lg:grid-cols-3">{[1,2,3].map((n) => <div key={n} className="h-72 animate-pulse rounded-2xl bg-slate-200 dark:bg-slate-800" />)}</div>}
    {!loading && <div className="grid gap-5 sm:grid-cols-2 lg:grid-cols-3">{products.map((product) => {
      const available = stock[product.product_id] ?? product.available;
      const sold = Math.max(0, product.initial_stock - available);
      const percent = product.initial_stock ? Math.min(100, (sold / product.initial_stock) * 100) : 100;
      return <article key={product.product_id} className="group flex flex-col overflow-hidden rounded-2xl border border-slate-200 bg-white shadow-sm dark:border-slate-800 dark:bg-slate-900">
        <div className="flex h-32 items-end justify-between bg-gradient-to-br from-indigo-600 via-violet-600 to-fuchsia-500 p-5 text-white"><span className="rounded-full bg-white/15 px-2 py-1 text-xs font-bold tracking-wider">{product.sku}</span><span className="text-4xl font-black opacity-30">{String(product.name.charAt(0)).toUpperCase()}</span></div>
        <div className="flex flex-1 flex-col p-5"><div className="flex items-start justify-between gap-3"><h2 className="text-xl font-bold">{product.name}</h2><span className="whitespace-nowrap text-sm font-bold">{formatMoney(product.price_minor, product.currency)}</span></div><p className="mt-2 min-h-10 text-sm text-slate-600 dark:text-slate-400">{product.description || "Limited inventory, built for the drop."}</p>
          <div className="mt-5"><div className="mb-2 flex justify-between text-xs font-semibold"><span>{available > 0 ? `${available} available` : "SOLD OUT"}</span><span className="text-slate-500">{sold}/{product.initial_stock} sold</span></div><div className="h-2 overflow-hidden rounded-full bg-slate-100 dark:bg-slate-800"><div className={`h-full rounded-full ${available === 0 ? "bg-rose-500" : "bg-indigo-500"}`} style={{ width: `${percent}%` }} /></div></div>
          <Link href={`/product/${product.product_id}`} className={`mt-5 rounded-xl px-4 py-3 text-center text-sm font-bold ${available === 0 ? "pointer-events-none bg-slate-100 text-slate-400 dark:bg-slate-800" : "bg-slate-950 text-white hover:bg-indigo-600 dark:bg-white dark:text-slate-950"}`}>{available === 0 ? "Sold out" : "View product"}</Link>
        </div>
      </article>;
    })}</div>}
    {!loading && products.length === 0 && !error && <div className="rounded-2xl border border-dashed border-slate-300 p-12 text-center text-slate-500">No products are available yet.</div>}
  </section>;
}

