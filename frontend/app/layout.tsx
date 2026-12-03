import type { Metadata } from "next";
import Link from "next/link";
import "./globals.css";
import { ApiStatusBanner } from "@/components/ApiStatusBanner";

export const metadata: Metadata = {
  title: "FlashSale Engine",
  description: "Distributed flash-sale and idempotent payment demo",
};

export default function RootLayout({ children }: Readonly<{ children: React.ReactNode }>) {
  return <html lang="en" className="h-full"><body className="min-h-full bg-slate-50 text-slate-950 dark:bg-slate-950 dark:text-slate-100">
    <header className="sticky top-0 z-30 border-b border-slate-200/80 bg-white/90 backdrop-blur dark:border-slate-800 dark:bg-slate-950/90">
      <div className="mx-auto flex max-w-7xl items-center justify-between gap-6 px-4 py-4 sm:px-6">
        <Link href="/" className="text-lg font-black tracking-tight"><span className="text-indigo-600">Flash</span>Sale<span className="text-slate-400">/</span><span className="text-sm font-semibold text-slate-500">engine</span></Link>
        <nav className="flex items-center gap-1 text-sm font-medium" aria-label="Main navigation">
          <Link className="rounded-lg px-3 py-2 hover:bg-slate-100 dark:hover:bg-slate-800" href="/">Catalog</Link>
          <Link className="rounded-lg px-3 py-2 hover:bg-slate-100 dark:hover:bg-slate-800" href="/orders">My Orders</Link>
          <Link className="rounded-lg px-3 py-2 hover:bg-slate-100 dark:hover:bg-slate-800" href="/ops">Ops</Link>
        </nav>
      </div>
      <ApiStatusBanner />
    </header>
    <main className="mx-auto w-full max-w-7xl flex-1 px-4 py-8 sm:px-6">{children}</main>
    <footer className="border-t border-slate-200 px-4 py-6 text-center text-xs text-slate-500 dark:border-slate-800">Distributed Flash-Sale &amp; Idempotent Payment Engine</footer>
  </body></html>;
}
