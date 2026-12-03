-- Moves a live hold into the paying set (lease). Wins only if the hold is still present and unexpired.
-- KEYS[1] holds ZSET  KEYS[2] paying ZSET  KEYS[3] hold key
-- ARGV[1] member "uid|oid"  ARGV[2] lease_ms  ARGV[3] order_id
-- Returns 1 = claimed, 0 = hold missing/expired
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local score = redis.call('ZSCORE', KEYS[1], ARGV[1])
if not score or tonumber(score) <= now then return 0 end
redis.call('ZREM', KEYS[1], ARGV[1])
local lease = tonumber(ARGV[2])
redis.call('ZADD', KEYS[2], now + lease, ARGV[1])
redis.call('SET', KEYS[3], ARGV[3], 'PX', lease)
return 1
