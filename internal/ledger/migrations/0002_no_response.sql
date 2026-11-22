-- upstream_no_response: a provider took the request and never answered, so the request is
-- charged its reservation. Apply it before rolling out a gateway that writes that outcome;
-- the gateway refuses to start without it.
--
-- NOT VALID skips the table scan while the ACCESS EXCLUSIVE lock is held. Run with psql
-- in autocommit, so VALIDATE scans in its own transaction under a lock that lets inserts
-- continue.
alter table allowance.requests drop constraint requests_outcome_check,
  add constraint requests_outcome_check check (outcome in
    ('ok','client_gone','upstream_unavailable','upstream_truncated','upstream_no_response')) not valid;
alter table allowance.requests validate constraint requests_outcome_check;
