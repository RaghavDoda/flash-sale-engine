import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { check, sleep } from 'k6';
import { BASE_URL, ADMIN_TOKEN, STOCK, SKU, mintJwt, resetSale, verify, writeSummary } from './lib/common.js';

const USERS = parseInt(__ENV.USERS || String(STOCK), 10);
const completed = new Counter('chaos_checkout_completed');
const unknown = new Counter('chaos_checkout_unknown');
const failed = new Counter('chaos_checkout_failed');
const unexpected = new Counter('chaos_checkout_unexpected');
const recoveryTimeouts = new Counter('chaos_recovery_timeouts');

export const options = {
  scenarios: { chaos: { executor: 'shared-iterations', vus: parseInt(__ENV.VUS || String(Math.min(USERS, 500)), 10), iterations: USERS, maxDuration: '10m' } },
  setupTimeout: '30s',
  teardownTimeout: '4m',
  thresholds: { chaos_checkout_unexpected: ['count==0'], chaos_recovery_timeouts: ['count==0'] },
};

http.setResponseCallback(http.expectedStatuses(200, 201, 202, 402, 409, 410, 429));

function adminPut(body) {
  return http.put(`${BASE_URL}/api/v1/admin/psp`, JSON.stringify(body), { headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${ADMIN_TOKEN}` } });
}

export function setup() {
  const sale = resetSale(SKU, STOCK);
  const chaos = adminPut({ latency_ms: 50, jitter_ms: 50, fail_rate: 0.2, timeout_after_success_rate: 0.1 });
  if (chaos.status !== 200) console.error(`failed to configure PSP: ${chaos.status} ${chaos.body}`);
  return { ...sale, runId: `${Date.now()}` };
}

export default function (data) {
  const index = exec.scenario.iterationInTest;
  const userId = `k6-chaos-${data.runId}-${index}`;
  const auth = `Bearer ${mintJwt(userId)}`;
  const reservation = http.post(`${BASE_URL}/api/v1/reservations`, JSON.stringify({ product_id: data.productId }), {
    headers: { 'Content-Type': 'application/json', Authorization: auth, 'Idempotency-Key': `reserve-${data.runId}-${index}` },
  });
  if (reservation.status !== 201) return;
  const orderId = reservation.json('order_id');
  const checkout = http.post(`${BASE_URL}/api/v1/checkout`, JSON.stringify({ order_id: orderId }), {
    headers: { 'Content-Type': 'application/json', Authorization: auth, 'Idempotency-Key': `checkout-${data.runId}-${index}` },
  });
  if (checkout.status === 200) completed.add(1);
  else if (checkout.status === 202) {
    unknown.add(1);
    for (let i = 0; i < 30; i += 1) {
      sleep(1);
      const order = http.get(`${BASE_URL}/api/v1/orders/${orderId}`, { headers: { Authorization: auth } });
      const status = order.json('status');
      if (status === 'COMPLETED') { completed.add(1); break; }
      if (status === 'FAILED' || status === 'EXPIRED') { failed.add(1); break; }
    }
  } else if (checkout.status === 402 || checkout.status === 410) failed.add(1);
  else if (![409, 429].includes(checkout.status)) { unexpected.add(1); console.error(`unexpected chaos checkout ${checkout.status}: ${checkout.body}`); }
  check(checkout, { 'chaos checkout response expected': (r) => [200, 202, 402, 409, 410, 429].includes(r.status) });
}

export function teardown(data) {
  let settled = false;
  for (let i = 0; i < 180; i += 1) {
    const response = verify(data.productId);
    if (response.status === 200) {
      const value = response.json();
      if (value.invariant_ok === true && value.pending_orders === 0) {
        console.log(`RECOVERED: ${JSON.stringify(value)}`);
        settled = true;
        break;
      }
    }
    sleep(1);
  }
  if (!settled) recoveryTimeouts.add(1);
  const restored = adminPut({ latency_ms: 80, jitter_ms: 40, fail_rate: 0, timeout_after_success_rate: 0 });
  check(restored, { 'PSP chaos restored': (r) => r.status === 200 });
}

export function handleSummary(data) { return writeSummary('checkout_chaos', data); }
