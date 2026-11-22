-- Routes: which provider served each request, at which position in its route, after how
-- many attempts, and the cache-write input Anthropic bills. Apply it before rolling out a
-- gateway that writes these columns; the gateway refuses to start without it.
--
-- A gateway from before 0003 keeps inserting while this runs and until it is replaced, so
-- every new column is nullable or has a default its rows are right under: that gateway
-- only served OpenAI, at the route's first target, in one attempt. Its rows keep a null
-- route; read the route as coalesce(route, model). Constant defaults and NOT VALID checks
-- skip the table rewrite and scan while the ACCESS EXCLUSIVE lock is held. Run with psql in
-- autocommit, so each VALIDATE scans in its own transaction under a lock that lets inserts
-- continue.
alter table allowance.requests
  add column if not exists route                    text,
  add column if not exists provider                 text     not null default 'openai',
  add column if not exists attempts                 smallint not null default 1,
  add column if not exists target_index             smallint not null default 0,
  add column if not exists cache_write_input_tokens bigint;
alter table allowance.requests
  drop constraint if exists requests_attempts_check,
  add constraint requests_attempts_check check (attempts >= 0) not valid,
  drop constraint if exists requests_target_index_check,
  add constraint requests_target_index_check check (target_index between 0 and 3) not valid,
  drop constraint if exists requests_cache_write_input_tokens_check,
  add constraint requests_cache_write_input_tokens_check check (cache_write_input_tokens >= 0) not valid;
alter table allowance.requests validate constraint requests_attempts_check;
alter table allowance.requests validate constraint requests_target_index_check;
alter table allowance.requests validate constraint requests_cache_write_input_tokens_check;
-- Backfill. On a large table run these in batches instead (README).
update allowance.requests set route = model where route is null;
update allowance.requests set cache_write_input_tokens = 0 where cache_write_input_tokens is null and input_tokens is not null;
