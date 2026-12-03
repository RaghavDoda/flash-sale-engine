import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { check } from 'k6';
import { BASE_URL, STOCK, SKU, mintJwt, resetSale, writeSummary } from './lib/common.js';

const RATE = parseInt(__ENV.RATE || '1000', 10);
const DURATION = __ENV.DURATION || '2m';
const reserveAttempts = new Counter('soak_reserve_attempts');

export const options = {
  scenarios: {
    constant_arrival: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: parseInt(__ENV.PREALLOCATED_VUS || '1000', 10),
      maxVUs: parseInt(__ENV.MAX_VUS || '10000', 10),
    },
  },
  thresholds: { http_req_failed: ['rate<0.01'], http_req_duration: ['p(99)<200'] },
};

export function setup() { return { ...resetSale(SKU, STOCK), runId: `${Date.now()}` }; }

// 409 SOLD_OUT and 429 are correct business outcomes under sustained load, not transport failures.
http.setResponseCallback(http.expectedStatuses(200, 201, 409, 429));

export default function (data) {
  const index = exec.scenario.iterationInTest;
  if (Math.random() < 0.7) {
    const response = http.get(`${BASE_URL}/api/v1/products`, { tags: { name: 'GET /products' } });
    check(response, { 'products endpoint responds': (r) => r.status === 200 });
    return;
  }
  reserveAttempts.add(1);
  const user = `k6-soak-${data.runId}-${index}`;
  const response = http.post(`${BASE_URL}/api/v1/reservations`, JSON.stringify({ product_id: data.productId }), {
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${mintJwt(user)}`, 'Idempotency-Key': `soak-${data.runId}-${index}` },
    tags: { name: 'POST /reservations' },
  });
  check(response, { 'reservation is handled': (r) => [200, 201, 409, 429].includes(r.status) });
}

export function handleSummary(data) { return writeSummary('soak', data); }
