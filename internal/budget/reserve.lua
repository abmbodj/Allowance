-- reserve.lua decides admission for one account in one atomic step and, when it admits,
-- commits the rate slot, both period charges and the hold together.
--
-- Invariant kept: for every period key, value = settled cost + live reservations <= cap.
-- Expiry of a hold never touches the counters, so an expired hold stays charged in full.
--
-- KEYS (all share the {app:user} hash tag):
--   1 tier   HASH  name, version
--   2 rate   STRING GCRA theoretical arrival time, microseconds (Redis clock)
--   3 day    STRING committed nano-dollars for the UTC day
--   4 month  STRING committed nano-dollars for the UTC month
--   5 hold   HASH a reserved nano-dollars, t tier, m max output tokens, created here
--
-- ARGV:
--   1 default tier name
--   2 day key expire-at, unix ms
--   3 month key expire-at, unix ms
--   4 hold TTL, ms
--   5 number of tier rows N
--   6.. N rows of 7 fields:
--        name, emission_us, burst_tolerance_us, day_cap, month_cap, amount, max_out
--      amount = -1 means the requested model is not in that tier.
--
-- Returns {code, tier, max_out, retry_ms, amount}
--   code 0 admitted, 1 rate limited, 2 day cap, 3 month cap,
--        4 model not in tier, 5 request larger than a whole period's cap.
--   retry_ms is set only for code 1. The gateway derives period resets itself.
--   amount is what the hold reserved, set only for code 0.
--   A reserve whose hold key already exists is a replay of an ambiguous earlier attempt:
--   it returns admitted with the tier, max_out and amount the hold was created with, even if
--   a tier push landed since, and changes nothing, so a retry can never charge twice.

local ROW = 7

local stored = redis.call('HGET', KEYS[1], 'name')
local want = stored or ARGV[1]

local n = tonumber(ARGV[5])
local row = nil
local fallback = nil
for i = 0, n - 1 do
  local base = 6 + i * ROW
  if ARGV[base] == want then row = base end
  if ARGV[base] == ARGV[1] then fallback = base end
end
-- A stored tier that left the config falls back to the default tier rather than failing.
if row == nil then row = fallback end

local tier       = ARGV[row]
local emission   = tonumber(ARGV[row + 1])
local tolerance  = tonumber(ARGV[row + 2])
local day_cap    = tonumber(ARGV[row + 3])
local month_cap  = tonumber(ARGV[row + 4])
local amount     = tonumber(ARGV[row + 5])
local max_out    = tonumber(ARGV[row + 6])

if redis.call('EXISTS', KEYS[5]) == 1 then
  local held = redis.call('HMGET', KEYS[5], 'a', 't', 'm')
  return {0, held[2], tonumber(held[3]), 0, tonumber(held[1])}
end

if amount < 0 then
  return {4, tier, 0, 0}
end
if amount > day_cap or amount > month_cap then
  return {5, tier, max_out, 0}
end

-- GCRA. Refusals below never consume a slot, because new_tat is written only on admit.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local tat = tonumber(redis.call('GET', KEYS[2]) or now)
if tat < now then tat = now end
local new_tat = tat + emission
local allow_at = new_tat - emission - tolerance
if now < allow_at then
  return {1, tier, max_out, math.ceil((allow_at - now) / 1000)}
end

local day = tonumber(redis.call('GET', KEYS[3]) or 0)
if day + amount > day_cap then
  return {2, tier, max_out, 0}
end
local month = tonumber(redis.call('GET', KEYS[4]) or 0)
if month + amount > month_cap then
  return {3, tier, max_out, 0}
end

redis.call('SET', KEYS[2], new_tat, 'PX', math.ceil((new_tat - now) / 1000) + 1000)
redis.call('INCRBY', KEYS[3], amount)
redis.call('PEXPIREAT', KEYS[3], ARGV[2])
redis.call('INCRBY', KEYS[4], amount)
redis.call('PEXPIREAT', KEYS[4], ARGV[3])
redis.call('HSET', KEYS[5], 'a', amount, 't', tier, 'm', max_out)
redis.call('PEXPIRE', KEYS[5], ARGV[4])
return {0, tier, max_out, 0, amount}
