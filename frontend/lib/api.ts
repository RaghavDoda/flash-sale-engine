import { API_BASE_URL, getGuestToken } from "./auth";
import type { ApiErrorBody, ApiResult, Order, OpsStats, Payment, Product, PspConfig, Reservation, Verify } from "./types";

export { API_BASE_URL };

export class ApiError extends Error {
  status: number;
  code: string;
  message: string;
  retryAfter: number | null;
  replayed: boolean;
  serverMs: number | null;
  requestId: string | null;
  data: unknown;
  constructor(status: number, code: string, message: string, meta: Partial<ApiResult<unknown>> = {}, retryAfter: number | null = null, data: unknown = null) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.message = message;
    this.retryAfter = retryAfter;
    this.replayed = meta.replayed ?? false;
    this.serverMs = meta.serverMs ?? null;
    this.requestId = meta.requestId ?? null;
    this.data = data;
  }
}

function serverMs(response: Response): number | null {
  const value = response.headers.get("Server-Timing") || "";
  const match = value.match(/dur=([\d.]+)/);
  return match ? Number(match[1]) : null;
}

async function request<T>(path: string, init: RequestInit = {}, options: { adminToken?: string; skipAuth?: boolean; retried?: boolean } = {}): Promise<ApiResult<T>> {
  const headers = new Headers(init.headers);
  if (init.body && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");
  if (options.adminToken) headers.set("Authorization", `Bearer ${options.adminToken}`);
  else if (!options.skipAuth) headers.set("Authorization", `Bearer ${await getGuestToken(false)}`);

  let response = await fetch(`${API_BASE_URL}${path}`, { ...init, headers });
  if (response.status === 401 && !options.adminToken && !options.retried) {
    headers.set("Authorization", `Bearer ${await getGuestToken(true)}`);
    response = await fetch(`${API_BASE_URL}${path}`, { ...init, headers });
  }

  const meta = {
    replayed: response.headers.get("Idempotent-Replayed") === "true",
    serverMs: serverMs(response),
    requestId: response.headers.get("X-Request-ID"),
  };
  let body: unknown = null;
  const text = await response.text();
  if (text) {
    try { body = JSON.parse(text); } catch { body = text; }
  }
  if (!response.ok) {
    const errorBody = body as Partial<ApiErrorBody>;
    const code = errorBody?.error?.code || `HTTP_${response.status}`;
    const message = errorBody?.error?.message || (typeof body === "string" ? body : response.statusText || "Request failed");
    const retry = Number(response.headers.get("Retry-After"));
    throw new ApiError(response.status, code, message, meta, Number.isFinite(retry) ? retry : null, body);
  }
  return { data: body as T, status: response.status, ...meta };
}

export const api = {
  products: () => request<{ products: Product[] }>("/api/v1/products", {}, { skipAuth: true }),
  product: (id: string) => request<Product>(`/api/v1/products/${encodeURIComponent(id)}`, {}, { skipAuth: true }),
  reserve: (product_id: string, idempotencyKey: string) => request<Reservation>("/api/v1/reservations", { method: "POST", headers: { "Idempotency-Key": idempotencyKey }, body: JSON.stringify({ product_id }) }),
  order: (id: string) => request<Order>(`/api/v1/orders/${encodeURIComponent(id)}`),
  orders: () => request<{ orders: Order[] }>("/api/v1/orders"),
  checkout: (order_id: string, idempotencyKey: string) => request<Payment>("/api/v1/checkout", { method: "POST", headers: { "Idempotency-Key": idempotencyKey }, body: JSON.stringify({ order_id }) }),
  opsStats: () => request<OpsStats>("/api/v1/ops/stats", {}, { skipAuth: true }),
  resetSale: (payload: { sku: string; stock: number; name?: string; price_minor?: number }, token: string) => request<{ product_id: string; sku: string; stock: number }>("/api/v1/admin/sale/reset", { method: "POST", body: JSON.stringify(payload) }, { adminToken: token }),
  verifySale: (productId: string, token: string) => request<Verify>(`/api/v1/admin/sale/verify?product_id=${encodeURIComponent(productId)}`, {}, { adminToken: token }),
  getPsp: (token: string) => request<PspConfig>("/api/v1/admin/psp", {}, { adminToken: token }),
  updatePsp: (config: PspConfig, token: string) => request<PspConfig>("/api/v1/admin/psp", { method: "PUT", body: JSON.stringify(config) }, { adminToken: token }),
};
