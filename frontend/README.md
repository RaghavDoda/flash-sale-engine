# FlashSale Engine frontend

Next.js App Router frontend for the Distributed Flash-Sale & Idempotent Payment Engine. The browser calls the Go API directly; Vercel never proxies API traffic.

## Local development

```powershell
Copy-Item .env.example .env.local
npm.cmd install
npm.cmd run dev
```

Start the API separately with `task dev`. The default API URL is `http://localhost:8080`. If the API is offline, the UI stays renderable and shows a retry banner.

Useful checks:

```powershell
npm.cmd run lint
npm.cmd run build
npm.cmd start
```

## Vercel deployment

1. Import the repository in Vercel and set **Root Directory** to `frontend/`.
2. Add `NEXT_PUBLIC_API_BASE_URL` separately for Preview and Production. Use `http://localhost:8080` for a local demo or an HTTPS tunnel URL for a remote demo.
3. Add the deployed Vercel origin (including preview origins as appropriate) to the backend `CORS_ORIGINS`.
4. Open the Vercel URL while the local API is running. Chrome may show a one-time Private Network Access prompt when a public HTTPS page calls localhost; allow it, or use the optional `task tunnel` URL instead.

The API URL is a public build-time environment variable by design. Authentication uses a short-lived guest JWT in browser `localStorage`, and checkout idempotency keys are kept in `sessionStorage` per order.
