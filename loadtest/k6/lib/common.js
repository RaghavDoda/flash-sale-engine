import http from 'k6/http';
import crypto from 'k6/crypto';
import encoding from 'k6/encoding';
import { check, fail } from 'k6';
import { textSummary } from './summary.js';

export const BASE_URL = __ENV.BASE_URL || 'http://localhost:8080';
export const ADMIN_TOKEN = __ENV.ADMIN_TOKEN || 'dev-admin-token';
export const JWT_SECRET = __ENV.JWT_SECRET || 'dev-jwt-secret';
export const STOCK = parseInt(__ENV.STOCK || '100', 10);
export const SKU = __ENV.SKU || 'FLASH-001';

export function b64url(value) {
  return encoding.b64encode(value, 'rawurl');
}

export function mintJwt(sub, lifetimeSeconds = 3600) {
  const now = Math.floor(Date.now() / 1000);
  const header = b64url(JSON.stringify({ alg: 'HS256', typ: 'JWT' }));
  const payload = b64url(JSON.stringify({ sub, iat: now, exp: now + lifetimeSeconds }));
  const signature = crypto.hmac('sha256', JWT_SECRET, `${header}.${payload}`, 'base64rawurl');
  return `${header}.${payload}.${signature}`;
}

export function adminParams(extra = {}) {
  return { headers: { Authorization: `Bearer ${ADMIN_TOKEN}`, 'Content-Type': 'application/json' }, ...extra };
}

export function userParams(userId, extra = {}) {
  return { headers: { Authorization: `Bearer ${mintJwt(userId)}`, 'Content-Type': 'application/json' }, ...extra };
}

export function serverMs(res) {
  const value = res.headers['Server-Timing'] || res.headers['Server-timing'] || '';
  const match = String(value).match(/dur=([\d.]+)/);
  return match ? parseFloat(match[1]) : null;
}

export function resetSale(sku = SKU, stock = STOCK) {
  const res = http.post(`${BASE_URL}/api/v1/admin/sale/reset`, JSON.stringify({ sku, stock }), adminParams());
  if (res.status !== 200) fail(`sale reset failed: ${res.status} ${res.body}`);
  return { productId: res.json('product_id'), stock };
}

export function verify(productId) {
  return http.get(`${BASE_URL}/api/v1/admin/sale/verify?product_id=${encodeURIComponent(productId)}`, adminParams());
}

export function writeSummary(name, data) {
  const timestamp = new Date().toISOString().replace(/[\s:.]/g, '-');
  return {
    stdout: textSummary(data),
    [`loadtest/results/${name}-${timestamp}.json`]: JSON.stringify(data, null, 2),
  };
}

export function jsonBody(res) {
  try { return res.json(); } catch (_) { return {}; }
}

export { check };
