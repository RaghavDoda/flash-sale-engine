import http from 'k6/http';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import { check } from 'k6';
import { BASE_URL, ADMIN_TOKEN, STOCK, SKU, mintJwt, resetSale, serverMs, verify, writeSummary } from './lib/common.js';

const VUS = parseInt(__ENV.VUS || '1000', 10);
const USERS = parseInt(__ENV.USERS || String(VUS * 5), 10);
const RETRY_PCT = parseFloat(__ENV.RETRY_PCT || '0.10');

const succeeded = new Counter('reservations_succeeded');
const replayed = new Counter('reservations_replayed');
const soldOut = new Counter('reservations_sold_out');
const rateLimited = new Counter('reservations_rate_limited');
const unexpected = new Counter('reservations_unexpected');
const replayMismatch = new Counter('replay_mismatch');
const invariantViolations = new Counter('invariant_violations');
const clientLatency = new Trend('reserve_latency_client', true);
const serverLatency = new Trend('reserve_latency_server', true);

export const options = {
  scenarios: { flash_sale_spike: { executor: 'shared-iterations', vus: VUS, iterations: USERS, maxDuration: '5m' } },
  thresholds: {
    reservations_succeeded: [`count<=${STOCK}`],
    reservations_unexpected: ['count==0'],
    replay_mismatch: ['count==0'],
    invariant_violations: ['count==0'],
    http_req_failed: ['rate<0.01'],
    // Everyone-in-the-same-millisecond is a correctness test: latency here is bounded by burst size /
    // single-threaded Redis throughput. The latency SLO is enforced by reserve_rate.js.
    'reserve_latency_server{outcome:sold_out}': ['p(50)<100'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  discardResponseBodies: false,
};

http.setResponseCallback(http.expectedStatuses(200, 201, 409, 429));

function classify(res) {
  let outcome = 'unexpected';
  if (res.status === 201) { succeeded.add(1); outcome = 'reserved'; }
  else if (res.status === 200) { replayed.add(1); outcome = 'replayed'; }
  else if (res.status === 409) { soldOut.add(1); outcome = 'sold_out'; }
  else if (res.status === 429) { rateLimited.add(1); outcome = 'rate_limited'; }
  else { unexpected.add(1); console.error(`unexpected reservation ${res.status}: ${res.body}`); }
  clientLatency.add(res.timings.duration, { outcome });
  const server = serverMs(res);
  if (server !== null) serverLatency.add(server, { outcome });
  return outcome;
}

export function setup() {
  const sale = resetSale(SKU, STOCK);
  return { ...sale, runId: `${Date.now()}`, expectedSucceeded: Math.min(STOCK, USERS) };
}

export default function (data) {
  const index = exec.scenario.iterationInTest;
  const userId = `k6-spike-${data.runId}-${index}`;
  const key = `rsv-${data.runId}-${index}`;
  const params = {
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${mintJwt(userId)}`, 'Idempotency-Key': key },
    tags: { name: 'POST /reservations' },
  };
  const body = JSON.stringify({ product_id: data.productId });
  const first = http.post(`${BASE_URL}/api/v1/reservations`, body, params);
  const firstOutcome = classify(first);
  check(first, { 'reservation status is expected': (r) => [200, 201, 409, 429].includes(r.status) });

  if (Math.random() < RETRY_PCT) {
    const retry = http.post(`${BASE_URL}/api/v1/reservations`, body, params);
    classify(retry);
    if (firstOutcome === 'reserved') {
      const sameOrder = retry.status === 200 && retry.json('order_id') === first.json('order_id');
      if (!check(retry, { 'retry replays same order': () => sameOrder })) replayMismatch.add(1);
    }
  }
}

export function teardown(data) {
  const response = verify(data.productId);
  const valid = response.status === 200;
  const value = valid ? response.json() : {};
  console.log(`VERIFY: ${JSON.stringify(value)}`);
  const ok = valid && check(value, {
    'no oversell': (v) => v.oversold === false,
    'zero drift': (v) => v.drift === 0,
    'pending equals active holds plus paying': (v) => v.pending_orders === v.active_holds + v.paying,
    'invariant ok': (v) => v.invariant_ok === true,
    'succeeded count equals pending orders when users reach stock': (v) => USERS < STOCK || v.pending_orders === data.expectedSucceeded,
  });
  if (!ok) invariantViolations.add(1);
}

export function handleSummary(data) { return writeSummary('reserve_spike', data); }
