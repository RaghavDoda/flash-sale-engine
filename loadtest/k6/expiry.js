import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { check, sleep } from 'k6';
import { BASE_URL, STOCK, SKU, mintJwt, resetSale, verify, writeSummary } from './lib/common.js';

const TTL = parseInt(__ENV.HOLD_TTL_SECONDS || '30', 10);
const reserved = new Counter('expiry_reservations');
const unexpected = new Counter('expiry_unexpected');

export const options = {
  scenarios: { fill_stock: { executor: 'shared-iterations', vus: parseInt(__ENV.VUS || String(STOCK), 10), iterations: STOCK, maxDuration: '5m' } },
  teardownTimeout: '5m',
  thresholds: { expiry_reservations: [`count==${STOCK}`], expiry_unexpected: ['count==0'] },
};

http.setResponseCallback(http.expectedStatuses(200, 201, 409, 429));

export function setup() { return { ...resetSale(SKU, STOCK), runId: `${Date.now()}` }; }

export default function (data) {
  const index = exec.scenario.iterationInTest;
  const user = `k6-expiry-${data.runId}-${index}`;
  const response = http.post(`${BASE_URL}/api/v1/reservations`, JSON.stringify({ product_id: data.productId }), {
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${mintJwt(user)}`, 'Idempotency-Key': `expiry-${data.runId}-${index}` },
  });
  if (response.status === 201) reserved.add(1);
  else if (![409, 429].includes(response.status)) { unexpected.add(1); console.error(`unexpected expiry reservation ${response.status}: ${response.body}`); }
  check(response, { 'expiry reservation response expected': (r) => [200, 201, 409, 429].includes(r.status) });
}

export function teardown(data) {
  sleep(TTL + 10);
  const response = verify(data.productId);
  const value = response.status === 200 ? response.json() : {};
  console.log(`VERIFY: ${JSON.stringify(value)}`);
  check(value, {
    'all stock returned': (v) => response.status === 200 && v.redis_available === STOCK,
    'all holds expired': (v) => v.active_holds === 0,
    'expired order count equals stock': (v) => v.expired_orders === STOCK,
    'expiry invariant': (v) => v.invariant_ok === true,
  });
}

export function handleSummary(data) { return writeSummary('expiry', data); }
