-- Non-public schema: Supabase's Data API exposes `public`, and this table holds end-user IDs.
create schema if not exists allowance;

create table if not exists allowance.requests (
  id                  uuid        primary key,          -- the budget hold id
  started_at          timestamptz not null,
  budget_month        date        not null,             -- month the Redis counters charged
  app                 text        not null,
  end_user            text        not null,
  tier                text        not null,
  model               text        not null,
  stream              boolean     not null,
  status              smallint    not null,             -- 0 = no response sent
  outcome             text        not null check (outcome in ('ok','client_gone','upstream_unavailable','upstream_truncated')),
  charge              text        not null check (charge  in ('actual','nothing','reserved')),
  settle              text        not null check (settle  in ('settled','overran','expired','unconfirmed')),
  input_tokens        bigint      check (input_tokens >= 0),          -- null = no usage report
  cached_input_tokens bigint      check (cached_input_tokens >= 0),
  output_tokens       bigint      check (output_tokens >= 0),
  cost_nanos          bigint      check (cost_nanos >= 0),            -- provider cost; null = unknown
  reserved_nanos      bigint      not null check (reserved_nanos >= 0),
  charged_nanos       bigint      not null check (charged_nanos >= 0),
  duration_ms         integer     not null,
  ttfb_ms             integer,
  overhead_us         integer     not null,
  check ((input_tokens is null) = (cost_nanos is null))
);

create index if not exists requests_user_month
  on allowance.requests (app, end_user, budget_month);
create index if not exists requests_month_tier
  on allowance.requests (budget_month, tier);
