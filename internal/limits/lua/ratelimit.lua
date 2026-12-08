-- Token bucket (DESIGN.md §6.2, ADR-0006). Runs atomically: Redis executes
-- a script without interleaving other commands, so two gateway instances
-- can never both take the last token.
--
-- KEYS[1]  rl:{tenant}                      hash {tokens, ts}
-- ARGV[1]  refill rate, tokens per second
-- ARGV[2]  burst (bucket size)
-- Returns {allowed (0|1), wait in microseconds until a token is available}.
--
-- Time comes from Redis TIME, not from the gateways: one clock for every
-- instance, so clock skew between them can't over-admit.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2]) -- microseconds
local rate = tonumber(ARGV[1]) / 1000000               -- tokens per microsecond
local burst = tonumber(ARGV[2])

local s = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens, ts = tonumber(s[1]), tonumber(s[2])
if tokens == nil or ts == nil then
  tokens, ts = burst, now -- a new or expired bucket starts full
end
if now > ts then
  tokens = math.min(burst, tokens + (now - ts) * rate)
  ts = now
end
tokens = math.min(burst, tokens) -- the burst may have been lowered by a reload

local allowed, wait = 0, 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
else
  wait = math.ceil((1 - tokens) / rate)
end
-- tostring would print 1.79e+15 and lose precision: format explicitly.
redis.call('HSET', KEYS[1], 'tokens', string.format('%.17g', tokens), 'ts', string.format('%.0f', ts))
-- A full bucket holds no information, so the key can expire once it would
-- have refilled.
redis.call('PEXPIRE', KEYS[1], math.ceil(burst / rate / 1000) + 1000)
return {allowed, wait}
