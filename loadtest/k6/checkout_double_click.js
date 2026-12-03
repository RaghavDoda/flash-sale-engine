import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { check } from 'k6';
import { BASE_URL, STOCK, SKU, mintJwt, resetSale, verify, writeSummary } from './lib/common.js';

const USERS = parseInt(__ENV.USERS || String(STOCK), 10);
const paymentSuccesses = new Counter('checkout_non_replayed_successes');
const replayed = new Counter('checkout_replayed');
const conflicts = new Counter('checkout_conflicts');
const declined = new Counter('checkout_declined');
const unexpected = new Counter('checkout_unexpected');
const orderFailures = new Counter('checkout_order_not_completed');

export const options = {
  scenarios: { double_click: { executor: 'shared-iterations', vus: parseInt(__ENV.VUS || String(Math.min(USERS, 1000)), 10), iterations: USERS, maxDuration: '10m' } },
  thresholds: {
    checkout_non_replayed_successes: [`count<=${STOCK}`],
    checkout_unexpected: ['count==0'],
    checkout_order_not_completed: ['count==0'],
  },
  discardResponseBodies: false,
};

http.setResponseCallback(http.expectedStatuses(200, 201, 202, 402, 409, 410, 429));

export function setup() {
  const sale = resetSale(SKU, STOCK);
  return { ...sale, runId: `${Date.now()}` };
}

export default function (data) {
  const index = exec.scenario.iterationInTest;
  const userId = `k6-double-${data.runId}-${index}`;
  const auth = `Bearer ${mintJwt(userId)}`;
  const reservation = http.post(`${BASE_URL}/api/v1/reservations`, JSON.stringify({ product_id: data.productId }), {
    headers: { 'Content-Type': 'application/json', Authorization: auth, 'Idempotency-Key': `reserve-${data.runId}-${index}` },
    tags: { name: 'POST /reservations' },
  });
  if (reservation.status !== 201) return;
  const orderId = reservation.json('order_id');
  const key = `checkout-${data.runId}-${index}`;
  const requests = Array.from({ length: 5 }, () => ({
    method: 'POST',
    url: `${BASE_URL}/api/v1/checkout`,
    body: JSON.stringify({ order_id: orderId }),
    params: { headers: { 'Content-Type': 'application/json', Authorization: auth, 'Idempotency-Key': key }, tags: { name: 'POST /checkout' } },
  }));
  const responses = http.batch(requests);
  let successful = 0;
  for (const response of responses) {
    const replayHeader = String(response.headers['Idempotent-Replayed'] || '').toLowerCase() === 'true';
    if (response.status === 200 && !replayHeader) { successful += 1; paymentSuccesses.add(1); }
    else if (response.status === 200 && replayHeader) replayed.add(1);
    else if (response.status === 409) conflicts.add(1);
    else if (response.status === 402) declined.add(1);
    else if (![202, 410, 429].includes(response.status)) { unexpected.add(1); console.error(`unexpected checkout ${response.status}: ${response.body}`); }
  }
  check(responses, { 'one non-replayed success or a payment response': (list) => successful === 1 || list.some((r) => [402, 202].includes(r.status)) });
  const order = http.get(`${BASE_URL}/api/v1/orders/${orderId}`, { headers: { Authorization: auth }, tags: { name: 'GET /orders/:id' } });
  if (order.status !== 200 || order.json('status') !== 'COMPLETED') orderFailures.add(1);
  check(order, { 'order is completed': (r) => r.status === 200 && r.json('status') === 'COMPLETED' });
}

export function teardown(data) {
  const response = verify(data.productId);
  const value = response.status === 200 ? response.json() : {};
  console.log(`VERIFY: ${JSON.stringify(value)}`);
  check(value, {
    'checkout invariant': (v) => response.status === 200 && v.invariant_ok === true,
    'one successful payment per completed order': (v) => v.succeeded_payments === v.completed_orders,
  });
}

export function handleSummary(data) { return writeSummary('checkout_double_click', data); }
