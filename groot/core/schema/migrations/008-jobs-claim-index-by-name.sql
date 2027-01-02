-- The claim index again, led by the job's name. 007 put the name last, so
-- a worker whose names were rare among the due jobs read all of them to
-- find its own. Led by the name, each name's waiting jobs are listed in
-- claim order (within a priority, the earliest run_at, then the oldest),
-- and a claim reads only the jobs it takes, whatever else waits.
DROP INDEX jobs_claim_idx;
CREATE INDEX jobs_claim_idx ON jobs (name, priority, run_at, created_at) WHERE state = 'created';
