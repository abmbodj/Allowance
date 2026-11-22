-- upstream_no_response: a provider took the request and never answered, so the request is
-- charged its reservation.
alter table allowance.requests drop constraint requests_outcome_check,
  add constraint requests_outcome_check check (outcome in
    ('ok','client_gone','upstream_unavailable','upstream_truncated','upstream_no_response'));
