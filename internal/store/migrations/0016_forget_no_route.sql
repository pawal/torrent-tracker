-- A host without IPv6 used to call every IPv6 tracker dead. Such a probe is now
-- unknown, which keeps the last verdict, so drop the wrong ones to start clean.
DELETE FROM probes WHERE result = 'dead' AND reason LIKE '%network is unreachable';
