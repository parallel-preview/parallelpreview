-- A fixed IP taken back from its account and the address actually given back to AWS are recorded apart.
--   released_at: the account no longer has this IP (reclaimed when idle, given back by the account, account deleted). Written the moment it is
--     taken back, so anyone who wants to use it from then on sees it is gone.
--   returned_at: unbound and given back on the AWS side. Until then the reaper keeps trying each round; only then is that address free on its gateway.
ALTER TABLE egress_ips ADD COLUMN IF NOT EXISTS returned_at TIMESTAMPTZ;
UPDATE egress_ips SET returned_at = released_at WHERE released_at IS NOT NULL AND returned_at IS NULL;
