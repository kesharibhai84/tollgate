-- Budget reservation (DESIGN.md §6.2, ADR-0008), atomic like every script.
--
-- KEYS[1]  budget:{tenant}:<yyyymm>        hash {spent, reserved}  (micro-USD)
-- KEYS[2]  budget:{tenant}:<yyyymm>:res    zset reservation id -> expiry (ms, Redis TIME)
-- KEYS[3]  budget:{tenant}:<yyyymm>:amt    hash reservation id -> amount
-- ARGV[1]  reservation id
-- ARGV[2]  amount to reserve
-- ARGV[3]  the monthly budget
-- ARGV[4]  reservation lifetime, ms
-- ARGV[5]  key lifetime, s
-- Returns {ok (0|1), spent, reserved}.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

-- Drop reservations whose request never reconciled (a crashed instance),
-- so they can't hold budget forever.
local expired = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now)
for _, id in ipairs(expired) do
  local a = tonumber(redis.call('HGET', KEYS[3], id) or '0')
  redis.call('HINCRBY', KEYS[1], 'reserved', -a)
  redis.call('HDEL', KEYS[3], id)
end
if #expired > 0 then
  redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
end

local spent = tonumber(redis.call('HGET', KEYS[1], 'spent') or '0')
local reserved = tonumber(redis.call('HGET', KEYS[1], 'reserved') or '0')
local amount, budget = tonumber(ARGV[2]), tonumber(ARGV[3])
if spent + reserved + amount > budget then
  return {0, spent, reserved}
end
redis.call('ZADD', KEYS[2], now + tonumber(ARGV[4]), ARGV[1])
redis.call('HSET', KEYS[3], ARGV[1], amount)
redis.call('HINCRBY', KEYS[1], 'reserved', amount)
for i = 1, 3 do
  redis.call('EXPIRE', KEYS[i], ARGV[5])
end
return {1, spent, reserved + amount}
