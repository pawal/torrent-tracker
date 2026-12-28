-- Disabling a name used to leave its intervals open, so retired names still
-- counted as holding live addresses. Close them where the measuring stopped.
INSERT INTO probe_history (endpoint_id, ip, family, result, reason, misses, since, until)
SELECT p.endpoint_id, p.ip, p.family, p.result, p.reason, p.misses, p.since, p.checked_at
  FROM probes p
  JOIN endpoints e ON e.id = p.endpoint_id
  JOIN trackers t ON t.id = e.tracker_id
 WHERE t.enabled = 0 AND p.since < p.checked_at;

DELETE FROM probes WHERE endpoint_id IN (
    SELECT e.id FROM endpoints e JOIN trackers t ON t.id = e.tracker_id WHERE t.enabled = 0
);

UPDATE ip_records SET active = 0
 WHERE active = 1 AND tracker_id IN (SELECT id FROM trackers WHERE enabled = 0);
