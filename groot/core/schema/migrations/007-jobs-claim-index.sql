-- The order a worker claims waiting jobs in (groot/jobs claim): within a
-- priority, the earliest run_at first, then the oldest. With it a claim
-- reads the few jobs it takes, not every job that is due. Only waiting
-- jobs are in it, so it stays as small as the backlog.
CREATE INDEX jobs_claim_idx ON jobs (priority, run_at, created_at, name) WHERE state = 'created';
