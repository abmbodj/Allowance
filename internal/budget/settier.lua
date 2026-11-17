-- settier.lua stores an app-pushed tier only when its version is newer than the stored one.
-- Replays and out-of-order pushes return the state that won, so the caller can see it.
--
-- KEYS:  1 tier HASH name, version
-- ARGV:  1 tier name (already validated against the policy), 2 version (integer, 1..2^53)
-- Returns {applied, name, version}

local cur = redis.call('HMGET', KEYS[1], 'name', 'version')
if cur[2] and tonumber(cur[2]) >= tonumber(ARGV[2]) then
  return {0, cur[1], cur[2]}
end
redis.call('HSET', KEYS[1], 'name', ARGV[1], 'version', ARGV[2])
return {1, ARGV[1], ARGV[2]}
