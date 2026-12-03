export type PaymentStatus = "SUCCEEDED" | "FAILED" | "UNKNOWN" | "PROCESSING";
export type OrderStatus = "PENDING" | "COMPLETED" | "EXPIRED" | "FAILED";

export interface Product {
  product_id: string;
  sku: string;
  name: string;
  description?: string;
  price_minor: number;
  currency: string;
  initial_stock: number;
  available: number;
  sold: number;
}

export interface Reservation {
  order_id: string;
  product_id: string;
  user_id: string;
  status: "PENDING";
  amount_minor: number;
  currency: string;
  expires_at: string;
  replayed?: boolean;
}

export interface Payment {
  payment_id: string;
  order_id: string;
  status: PaymentStatus;
  amount_minor: number;
  currency: string;
  psp_reference?: string | null;
  created_at: string;
}

export interface Order {
  order_id: string;
  product_id: string;
  user_id: string;
  status: OrderStatus;
  amount_minor: number;
  currency: string;
  expires_at: string;
  created_at: string;
  updated_at: string;
  payment: Payment | null;
}

export interface OpsStats {
  instance_id: string;
  uptime_s: number;
  rps_1s: number;
  rps_10s: number;
  reservation_latency_ms: LatencyStats;
  checkout_latency_ms: LatencyStats;
  outcomes: Record<string, number>;
  pg_pool: Record<string, number>;
  redis_pool: Record<string, number>;
  products: OpsProduct[];
}

export interface LatencyStats {
  p50: number;
  p95: number;
  p99: number;
  max: number;
}

export interface OpsProduct {
  product_id: string;
  sku: string;
  name: string;
  initial_stock: number;
  available: number;
  active_holds: number;
  paying: number;
  sold: number;
  drift: number;
}

export interface Verify {
  product_id: string;
  initial_stock: number;
  pg_stock_count: number;
  completed_orders: number;
  pending_orders: number;
  expired_orders: number;
  failed_orders: number;
  succeeded_payments: number;
  double_charged_orders: number;
  redis_available: number;
  active_holds: number;
  paying: number;
  drift: number;
  oversold: boolean;
  invariant_ok: boolean;
  checked_at: string;
}

export interface PspConfig {
  latency_ms: number;
  jitter_ms: number;
  fail_rate: number;
  timeout_after_success_rate: number;
}

export interface ApiErrorBody {
  error: {
    code: string;
    message: string;
  };
}

export interface ApiResult<T> {
  data: T;
  status: number;
  replayed: boolean;
  serverMs: number | null;
  requestId: string | null;
}
