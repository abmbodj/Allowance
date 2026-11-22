-- Routes: which provider served each request, at which position in its route, after how
-- many attempts, and the cache-write input Anthropic bills. Apply it before rolling out a
-- gateway that writes these columns; the gateway refuses to start without it.
alter table allowance.requests
  add column if not exists route                    text,
  add column if not exists provider                 text,
  add column if not exists attempts                 smallint not null default 1 check (attempts between 0 and 8),
  add column if not exists target_index             smallint not null default 0 check (target_index between 0 and 3),
  add column if not exists cache_write_input_tokens bigint check (cache_write_input_tokens >= 0);
update allowance.requests set route = model, provider = 'openai' where route is null;
update allowance.requests set cache_write_input_tokens = 0 where cache_write_input_tokens is null and input_tokens is not null;
alter table allowance.requests alter column route set not null, alter column provider set not null;
