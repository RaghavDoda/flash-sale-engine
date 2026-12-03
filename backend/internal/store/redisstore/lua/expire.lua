-- Sweeper: atomically expires due holds of one product.
-- KEYS[1] stock  KEYS[2] holds ZSET  KEYS[3] hold-key prefix "fs:{pid}:hold:" (same hash slot)
-- ARGV[1] limit
-- Returns the expired members "uid|oid"
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local due = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now, 'LIMIT', 0, tonumber(ARGV[1]))
local out = {}
for _, member in ipairs(due) do
  if redis.call('ZREM', KEYS[2], member) == 1 then
    local sep = string.find(member, '|', 1, true)
    local uid = string.sub(member, 1, sep - 1)
    local oid = string.sub(member, sep + 1)
    local hk = KEYS[3] .. uid
    if redis.call('GET', hk) == oid then redis.call('DEL', hk) end
    redis.call('INCRBY', KEYS[1], 1)
    out[#out + 1] = member
  end
end
return out
