-- settle.lua turns a hold into its actual cost, at most once, and answers a replay with
-- the first result.
--
-- The hold key is a single-use token that outlives its settle. The first settle moves the
-- counters and records its charge on the hold (HSET keeps the TTL), so a settle replayed
-- after a lost reply, by the client or by a driver retry, changes nothing and returns the
-- same charge. A settle after expiry finds no hold, and expiry already left the full
-- reservation charged, so no path refunds twice or refunds an expired hold.
--
-- KEYS (same {app:user} hash tag):
--   1 hold   HASH a reserved nano-dollars, t tier, m max output tokens, written by reserve.lua;
--            s charged nano-dollars and v bound violated (0 or 1), written here
--   2 day    the day counter this hold was reserved against (not today's, if midnight passed)
--   3 month  the month counter this hold was reserved against
--
-- ARGV:
--   1 actual cost in nano-dollars, or -1 to keep the full reservation
--
-- Returns {state, charged, bound_violated}
--   state 0 means the hold expired (or never existed), and nothing changed.
--   state 1 means this call settled the hold.
--   state 2 means an earlier call settled it; charged and bound_violated are that call's.
--   bound_violated 1 means actual exceeded the reservation. The excess is still charged,
--   because the counter tracks real provider cost, and the gateway logs it loudly.

local h = redis.call('HMGET', KEYS[1], 'a', 's', 'v')
if not h[1] then
  return {0, 0, 0}
end
if h[2] then
  return {2, tonumber(h[2]), tonumber(h[3])}
end
local reserved = tonumber(h[1])

local actual = tonumber(ARGV[1])
if actual < 0 then actual = reserved end

local delta = actual - reserved
if delta ~= 0 then
  -- The counters outlive every hold by days (see the expire-at in reserve.lua), so a
  -- missing counter means it was deleted out of band. Never recreate it without a TTL.
  for i = 2, 3 do
    if redis.call('EXISTS', KEYS[i]) == 1 then
      redis.call('INCRBY', KEYS[i], delta)
    end
  end
end

local violated = 0
if delta > 0 then violated = 1 end
redis.call('HSET', KEYS[1], 's', actual, 'v', violated)
return {1, actual, violated}
