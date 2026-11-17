-- settle.lua turns a hold into its actual cost, at most once.
--
-- The hold key is the single-use token. GETDEL makes settle-after-settle and
-- settle-after-expiry no-ops, and expiry already left the full reservation charged,
-- so there is no path that refunds twice or refunds an expired hold.
--
-- KEYS (same {app:user} hash tag):
--   1 hold   STRING reserved nano-dollars
--   2 day    the day counter this hold was reserved against (not today's, if midnight passed)
--   3 month  the month counter this hold was reserved against
--
-- ARGV:
--   1 actual cost in nano-dollars, or -1 to keep the full reservation
--
-- Returns {settled, bound_violated}
--   settled 0 means the hold was already settled or expired, and nothing changed.
--   bound_violated 1 means actual exceeded the reservation. The excess is still charged,
--   because the counter tracks real provider cost, and the gateway logs it loudly.

local reserved = redis.call('GETDEL', KEYS[1])
if not reserved then
  return {0, 0}
end
reserved = tonumber(reserved)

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

if delta > 0 then
  return {1, 1}
end
return {1, 0}
