-- Returns a unit to stock. ZREM decides the single winner between racing releasers.
-- KEYS[1] stock  KEYS[2] paying ZSET  KEYS[3] holds ZSET  KEYS[4] hold key
-- ARGV[1] member "uid|oid"  ARGV[2] order_id
-- Returns new stock, or -1 if nothing to release (already committed/released/expired)
local removed = redis.call('ZREM', KEYS[2], ARGV[1])
if removed == 0 then removed = redis.call('ZREM', KEYS[3], ARGV[1]) end
if redis.call('GET', KEYS[4]) == ARGV[2] then redis.call('DEL', KEYS[4]) end
if removed == 1 then
  return redis.call('INCRBY', KEYS[1], 1)
end
return -1
