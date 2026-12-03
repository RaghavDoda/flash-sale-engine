import http from 'k6/http';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import { check } from 'k6';
import { BASE_URL, STOCK, SKU, mintJwt, resetSale, serverMs, verify, writeSummary } from './lib/common.js';

// Flash-sale traffic spike measured as arrival rate (requests/second), the way latency SLOs are defined.
// reserve_spike.js covers the "everyone in the same millisecond" correctness case.
const RATE = parseInt(__ENV.RATE || '3000', 10);
const RAMP = __ENV.RAMP || '5s';
const HOLD = __ENV.HOLD || '20s';

const succeeded = new Counter('reservations_succeeded');
const soldOut = new Counter('reservations_sold_out');
const rateLimited = new Counter('reservations_rate_limited');
const unexpected = new Counter('reservations_unexpected');
const invariantViolations = new Counter('invariant_violations');
const serverLatency = new Trend('reserve_latency_server', true);

export const options = {
  scenarios: {
    flash_sale_rate: {
      executor: 'ramping-arrival-rate',
      startRate: 0,
      timeUnit: '1s',
      preAllocatedVUs: parseInt(__ENV.PREALLOCATED_VUS || '2000', 10),
      maxVUs: parseInt(__ENV.MAX_VUS || '6000', 10),
      stages: [
        { target: RATE, duration: RAMP },
        { target: RATE, duration: HOLD },
      ],
    },
  },
  thresholds: {
    reservations_succeeded: [`count<=${STOCK}`],
    reservations_unexpected: ['count==0'],
    invariant_violations: ['count==0'],
    http_req_failed: ['rate<0.01'],
    reserve_latency_server: ['p(95)<50', 'p(99)<100'],
    'http_req_duration{name:POST /reservations}': ['p(95)<100'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

http.setResponseCallback(http.expectedStatuses(200, 201, 409, 429));

export function setup() {
  return { ...resetSale(SKU, STOCK), runId: `${Date.now()}` };
}

export default function (data) {
  const i = exec.scenario.iterationInTest;
  const res = http.post(`${BASE_URL}/api/v1/reservations`, JSON.stringify({ product_id: data.productId }), {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${mintJwt(`k6-rate-${data.runId}-${i}`)}`,
      'Idempotency-Key': `rate-${data.runId}-${i}`,
    },
    tags: { name: 'POST /reservations' },
  });
  let outcome = 'unexpected';
  if (res.status === 201) { succeeded.add(1); outcome = 'reserved'; }
  else if (res.status === 409) { soldOut.add(1); outcome = 'sold_out'; }
  else if (res.status === 429) { rateLimited.add(1); outcome = 'rate_limited'; }
  else { unexpected.add(1); console.error(`unexpected ${res.status}: ${res.body}`); }
  const s = serverMs(res);
  if (s !== null) serverLatency.add(s, { outcome });
  check(res, { 'reservation handled': (r) => [201, 409, 429].includes(r.status) });
}

export function teardown(data) {
  const res = verify(data.productId);
  const v = res.status === 200 ? res.json() : {};
  console.log(`VERIFY: ${JSON.stringify(v)}`);
  const ok = check(v, {
    'no oversell': (x) => x.oversold === false,
    'zero drift': (x) => x.drift === 0,
    'invariant ok': (x) => x.invariant_ok === true,
  });
  if (!ok) invariantViolations.add(1);
}

export function handleSummary(data) { return writeSummary('reserve_rate', data); }
