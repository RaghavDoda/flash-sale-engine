-- Finalizes a sold unit: it already left Redis stock, so only bookkeeping is removed.
-- KEYS[1] paying ZSET  KEYS[2] holds ZSET  KEYS[3] hold key
-- ARGV[1] member  ARGV[2] order_id
-- Returns 1 if a paying/hold entry was removed, 0 otherwise
local removed = redis.call('ZREM', KEYS[1], ARGV[1])
if removed == 0 then removed = redis.call('ZREM', KEYS[2], ARGV[1]) end
if redis.call('GET', KEYS[3]) == ARGV[2] then redis.call('DEL', KEYS[3]) end
return removed
