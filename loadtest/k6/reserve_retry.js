import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { check } from 'k6';
import { BASE_URL, STOCK, SKU, mintJwt, resetSale, verify, writeSummary } from './lib/common.js';

const USERS = parseInt(__ENV.USERS || String(STOCK), 10);
const MIN_RETRIES = parseInt(__ENV.MIN_RETRIES || '3', 10);
const MAX_RETRIES = parseInt(__ENV.MAX_RETRIES || '10', 10);
const usersWithOne = new Counter('retry_users_exactly_one_hold');
const mismatches = new Counter('retry_order_mismatch');
const unexpected = new Counter('retry_unexpected');

export const options = {
  scenarios: { one_user_per_vu: { executor: 'per-vu-iterations', vus: USERS, iterations: 1, maxDuration: '5m' } },
  thresholds: {
    retry_users_exactly_one_hold: [`count==${Math.min(USERS, STOCK)}`],
    retry_order_mismatch: ['count==0'],
    retry_unexpected: ['count==0'],
  },
  discardResponseBodies: false,
};

http.setResponseCallback(http.expectedStatuses(200, 201, 409, 429));

export function setup() {
  const sale = resetSale(SKU, STOCK);
  return { ...sale, runId: `${Date.now()}` };
}

export default function (data) {
  const userIndex = __VU - 1;
  const userId = `k6-retry-${data.runId}-${userIndex}`;
  const key = `retry-${data.runId}-${userIndex}`;
  const headers = { 'Content-Type': 'application/json', Authorization: `Bearer ${mintJwt(userId)}`, 'Idempotency-Key': key };
  const body = JSON.stringify({ product_id: data.productId });
  const attempts = MIN_RETRIES + Math.floor(Math.random() * (MAX_RETRIES - MIN_RETRIES + 1));
  let first = null;
  let orderId = null;
  let ok = true;
  for (let i = 0; i < attempts; i += 1) {
    const response = http.post(`${BASE_URL}/api/v1/reservations`, body, { headers, tags: { name: 'POST /reservations' } });
    if (i === 0) first = response;
    if (response.status === 201) {
      if (orderId !== null) ok = false;
      orderId = response.json('order_id');
    } else if (response.status === 200) {
      if (orderId === null) orderId = response.json('order_id');
      if (response.json('order_id') !== orderId) ok = false;
    } else if (response.status === 409 || response.status === 429) {
      // A user beyond available stock is allowed to be sold out/rate limited.
    } else {
      unexpected.add(1);
      ok = false;
    }
  }
  const exactlyOne = first && (first.status === 201 || first.status === 200) && orderId !== null;
  if (exactlyOne && ok) usersWithOne.add(1);
  else if (exactlyOne) mismatches.add(1);
  check(first, { 'first retry response is expected': (r) => r && [200, 201, 409, 429].includes(r.status) });
}

export function teardown(data) {
  const response = verify(data.productId);
  if (response.status === 200) {
    const value = response.json();
    check(value, { 'retry run keeps invariant': (v) => v.oversold === false && v.invariant_ok === true });
  }
}

export function handleSummary(data) { return writeSummary('reserve_retry', data); }
