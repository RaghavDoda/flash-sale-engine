-- KEYS[1] fs:{pid}:stock   KEYS[2] fs:{pid}:hold:<uid>   KEYS[3] fs:{pid}:holds (ZSET)
-- ARGV[1] order_id   ARGV[2] ttl_ms   ARGV[3] user_id   ARGV[4] qty
-- Returns {code, order_id, expires_at_ms, remaining}
--   code: 2=RESERVED, 1=EXISTING, 0=SOLD_OUT, -1=SALE_NOT_ACTIVE
local function now_ms()
  local t = redis.call('TIME')
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end

local existing = redis.call('GET', KEYS[2])
if existing then
  local score = redis.call('ZSCORE', KEYS[3], ARGV[3] .. '|' .. existing)
  if score then return {1, existing, tonumber(score), -1} end
  return {1, existing, now_ms() + redis.call('PTTL', KEYS[2]), -1}
end

local stock = redis.call('GET', KEYS[1])
if not stock then return {-1, '', 0, -1} end
local qty = tonumber(ARGV[4])
if tonumber(stock) < qty then return {0, '', 0, tonumber(stock)} end

local ttl_ms     = tonumber(ARGV[2])
local remaining  = redis.call('DECRBY', KEYS[1], qty)
local expires_at = now_ms() + ttl_ms
redis.call('SET',  KEYS[2], ARGV[1], 'PX', ttl_ms)
redis.call('ZADD', KEYS[3], expires_at, ARGV[3] .. '|' .. ARGV[1])
return {2, ARGV[1], expires_at, remaining}
