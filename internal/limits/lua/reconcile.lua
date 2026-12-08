-- Replace a reservation with the actual cost (ADR-0008).
--
-- KEYS as in reserve.lua.
-- ARGV[1]  reservation id
-- ARGV[2]  actual cost, micro-USD
-- ARGV[3]  key lifetime, s
-- Returns the month's spend after this call.
--
-- If the reservation already expired, the actual cost is still added: the
-- money was spent whether or not the reservation was still there.
local a = redis.call('HGET', KEYS[3], ARGV[1])
if a then
  redis.call('HINCRBY', KEYS[1], 'reserved', -tonumber(a))
  redis.call('HDEL', KEYS[3], ARGV[1])
  redis.call('ZREM', KEYS[2], ARGV[1])
end
local spent = redis.call('HINCRBY', KEYS[1], 'spent', tonumber(ARGV[2]))
for i = 1, 3 do
  redis.call('EXPIRE', KEYS[i], ARGV[3])
end
return spent
