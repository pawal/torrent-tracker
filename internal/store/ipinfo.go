package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// IPInfo is the stored network placement of a single address.
type IPInfo struct {
	IP          string    `json:"ip"`
	Family      int       `json:"family"`
	ASN         int       `json:"asn,omitempty"`
	ASName      string    `json:"as_name,omitempty"`
	Prefix      string    `json:"prefix,omitempty"`
	RIR         string    `json:"rir,omitempty"`
	Country     string    `json:"country,omitempty"`
	Allocated   string    `json:"allocated,omitempty"`
	NetworkName string    `json:"network_name,omitempty"`
	Org         string    `json:"org,omitempty"`
	City        string    `json:"city,omitempty"`
	Latitude    float64   `json:"latitude,omitempty"`
	Longitude   float64   `json:"longitude,omitempty"`
	Sources     string    `json:"sources,omitempty"`
	FetchedAt   time.Time `json:"fetched_at"`
	Error       string    `json:"error,omitempty"`
}

// Holder is the most useful human-readable owner of the address. The AS name
// comes first because RDAP's org is often the maintainer handle rather than a
// company: AS24940 is "HOS-GUN" by org and "HETZNER-AS - Hetzner Online GmbH"
// by AS name. Org stays in the JSON, where it names the party leasing a prefix.
func (i IPInfo) Holder() string {
	for _, s := range []string{i.ASName, i.Org, i.NetworkName} {
		if s != "" {
			return s
		}
	}
	return ""
}

// fillFrom takes from prev whatever this lookup left blank.
func (i *IPInfo) fillFrom(prev IPInfo) {
	i.ASN = cmp.Or(i.ASN, prev.ASN)
	i.ASName = cmp.Or(i.ASName, prev.ASName)
	i.Prefix = cmp.Or(i.Prefix, prev.Prefix)
	i.RIR = cmp.Or(i.RIR, prev.RIR)
	i.Country = cmp.Or(i.Country, prev.Country)
	i.Allocated = cmp.Or(i.Allocated, prev.Allocated)
	i.NetworkName = cmp.Or(i.NetworkName, prev.NetworkName)
	i.Org = cmp.Or(i.Org, prev.Org)
	i.City = cmp.Or(i.City, prev.City)
	if i.Latitude == 0 && i.Longitude == 0 {
		i.Latitude, i.Longitude = prev.Latitude, prev.Longitude
	}
	i.Sources = cmp.Or(i.Sources, prev.Sources)
}

const ipInfoColumns = `ip, family, asn, as_name, prefix, rir, country, allocated,
	network_name, org, city, latitude, longitude, sources, fetched_at, error`

func scanIPInfo(sc scanner) (IPInfo, error) {
	var (
		i       IPInfo
		fetched string
	)
	err := sc.Scan(&i.IP, &i.Family, &i.ASN, &i.ASName, &i.Prefix, &i.RIR, &i.Country,
		&i.Allocated, &i.NetworkName, &i.Org, &i.City, &i.Latitude, &i.Longitude,
		&i.Sources, &fetched, &i.Error)
	if err != nil {
		return i, err
	}
	i.FetchedAt, err = parseTime(fetched)
	return i, err
}

// IPInfoFor returns the stored placement for one address.
func (s *Store) IPInfoFor(ctx context.Context, ip string) (IPInfo, error) {
	info, err := scanIPInfo(s.db.QueryRowContext(ctx,
		`SELECT `+ipInfoColumns+` FROM ip_info WHERE ip = ?`, ip))
	if errors.Is(err, sql.ErrNoRows) {
		return IPInfo{}, fmt.Errorf("%q: %w", ip, ErrNotFound)
	}
	return info, err
}

// PutIPInfo upserts an address's placement. A changed origin AS is recorded in
// the change feed against every tracker currently pointing at the address.
func (s *Store) PutIPInfo(ctx context.Context, info IPInfo, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	prev, err := scanIPInfo(tx.QueryRowContext(ctx,
		`SELECT `+ipInfoColumns+` FROM ip_info WHERE ip = ?`, info.IP))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Blanks are what a failed source left. Past a move of AS they are not ours
	// to fill: the old name belongs to the old network.
	if info.ASN == 0 || info.ASN == prev.ASN {
		info.fillFrom(prev)
	}

	ts := fmtTime(now)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO ip_info (`+ipInfoColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET
			family = excluded.family, asn = excluded.asn, as_name = excluded.as_name,
			prefix = excluded.prefix, rir = excluded.rir, country = excluded.country,
			allocated = excluded.allocated, network_name = excluded.network_name,
			org = excluded.org, city = excluded.city, latitude = excluded.latitude,
			longitude = excluded.longitude, sources = excluded.sources,
			fetched_at = excluded.fetched_at, error = excluded.error`,
		info.IP, info.Family, info.ASN, info.ASName, info.Prefix, info.RIR, info.Country,
		info.Allocated, info.NetworkName, info.Org, info.City, info.Latitude, info.Longitude,
		info.Sources, ts, info.Error)
	if err != nil {
		return fmt.Errorf("upsert ip_info %s: %w", info.IP, err)
	}

	// Only a genuine move counts: ignore the first observation, and ignore a
	// lookup that simply failed to determine the AS this time round.
	if prev.ASN != 0 && info.ASN != 0 && prev.ASN != info.ASN {
		detail := fmt.Sprintf("%s: AS%d %s -> AS%d %s",
			info.IP, prev.ASN, orUnknown(prev.ASName), info.ASN, orUnknown(info.ASName))

		trackerIDs, err := trackersOn(ctx, tx, info.IP)
		if err != nil {
			return err
		}
		for _, id := range trackerIDs {
			if err := insertChange(ctx, tx, id, ts, ChangeASNChanged, info.IP, info.Family, detail); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

// trackersOn lists the trackers currently resolving to an address, so a change
// of network can be recorded against each of them.
func trackersOn(ctx context.Context, tx *sql.Tx, ip string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT tracker_id FROM ip_records WHERE ip = ? AND active = 1`, ip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func orUnknown(s string) string {
	if s == "" {
		return "(unknown)"
	}
	return s
}

// retryAfter is how long a failed lookup waits for another try.
const retryAfter = 24 * time.Hour

// IPsNeedingEnrichment returns observed addresses that have never been enriched,
// whose data is older than maxAge, or whose last lookup failed a day ago, oldest
// first.
//
// Probed addresses count as observed, not just recorded ones. A rolling family
// keeps no address records, so drawing only on those left it blind to its own
// pool: the prefixes it collapses onto would freeze at whatever was known the
// run it rolled.
func (s *Store) IPsNeedingEnrichment(ctx context.Context, maxAge time.Duration, now time.Time, limit int) ([]IPRecord, error) {
	if limit <= 0 {
		limit = 500
	}
	cutoff, retry := fmtTime(now.Add(-maxAge)), fmtTime(now.Add(-retryAfter))
	return queryAll(ctx, s, func(sc scanner) (IPRecord, error) {
		var r IPRecord
		err := sc.Scan(&r.IP, &r.Family)
		return r, err
	}, `
		WITH observed(ip, family) AS (
			SELECT ip, family FROM ip_records WHERE active = 1 AND is_prefix = 0
			UNION
			SELECT ip, family FROM probes
		)
		SELECT o.ip, o.family
		FROM observed o
		LEFT JOIN ip_info i ON i.ip = o.ip
		WHERE i.ip IS NULL OR i.fetched_at < ? OR (i.error != '' AND i.fetched_at < ?)
		ORDER BY COALESCE(i.fetched_at, ''), o.ip
		LIMIT ?`, cutoff, retry, limit)
}

// ipInfoSelect opens every query that reads whole placement rows.
var ipInfoSelect = `SELECT ` + prefixed(ipInfoColumns, "i") + ` FROM ip_info i `

// ipInfoBy runs a placement query and keys the rows by address.
func (s *Store) ipInfoBy(ctx context.Context, where string, args ...any) (map[string]IPInfo, error) {
	out := map[string]IPInfo{}
	err := s.eachRow(ctx, ipInfoSelect+where, args, func(sc scanner) error {
		info, err := scanIPInfo(sc)
		if err != nil {
			return err
		}
		out[info.IP] = info
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// IPInfoForTracker returns placement keyed by address for one tracker's whole
// history. Prefix records are keyed by CIDR, taking any one address inside.
func (s *Store) IPInfoForTracker(ctx context.Context, trackerID int64) (map[string]IPInfo, error) {
	out, err := s.ipInfoBy(ctx,
		`WHERE i.ip IN (SELECT ip FROM ip_records WHERE tracker_id = ?)`, trackerID)
	if err != nil {
		return nil, err
	}

	prefixes, err := s.ipInfoBy(ctx, `
		WHERE i.prefix IN (SELECT ip FROM ip_records WHERE tracker_id = ? AND is_prefix = 1)
		GROUP BY i.prefix`, trackerID)
	if err != nil {
		return nil, err
	}
	for _, info := range prefixes {
		info.IP = info.Prefix
		out[info.Prefix] = info
	}
	return out, nil
}

// AllIPInfo returns placement for every currently active address, keyed by
// address, for the list view.
func (s *Store) AllIPInfo(ctx context.Context) (map[string]IPInfo, error) {
	return s.ipInfoBy(ctx, `WHERE i.ip IN (SELECT ip FROM ip_records WHERE active = 1)`)
}

// PrefixMap returns the prefix each enriched address sits in.
func (s *Store) PrefixMap(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	err := s.eachRow(ctx, `SELECT ip, prefix FROM ip_info WHERE prefix != ''`,
		nil, func(sc scanner) error {
			var ip, prefix string
			if err := sc.Scan(&ip, &prefix); err != nil {
				return err
			}
			out[ip] = prefix
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// KnownPrefixes returns every distinct prefix enrichment has recorded.
func (s *Store) KnownPrefixes(ctx context.Context) ([]string, error) {
	return queryAll(ctx, s, scanString,
		`SELECT DISTINCT prefix FROM ip_info WHERE prefix != '' ORDER BY prefix`)
}

// prefixed qualifies a bare column list with a table alias.
func prefixed(columns, alias string) string {
	parts := strings.Split(columns, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// holderLabel is Holder() in SQL, for the queries that roll addresses up.
const holderLabel = `COALESCE(NULLIF(i.as_name, ''), NULLIF(i.org, ''), i.network_name, '')`

// recordInfoJoin ties a record to its enrichment: addresses join on the
// address, prefix records on the prefix they stand for.
const recordInfoJoin = `JOIN ip_info i ON (r.is_prefix = 0 AND i.ip = r.ip)
		                     OR (r.is_prefix = 1 AND i.prefix = r.ip)`

// listedScope holds a rollup to the trackers every other view shows. A retired
// name keeps its addresses, and counting it stranded the totals. A parked name's
// addresses are the parking host's, so counting those credited a parking
// provider's AS with hosting trackers.
const listedScope = `JOIN trackers t ON t.id = r.tracker_id
		                     WHERE r.active = 1 AND t.enabled = 1 AND t.control = 0
		                       AND t.parked = 0`

// NetworkStat aggregates active addresses by network or registry.
type NetworkStat struct {
	Key      string `json:"key"`
	Label    string `json:"label,omitempty"`
	Trackers int    `json:"trackers"`
	IPs      int    `json:"ips"`
}

// TopNetworks summarises which ASes the tracked hosts actually live in.
func (s *Store) TopNetworks(ctx context.Context, limit int) ([]NetworkStat, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	return s.networkStats(ctx, `
		SELECT CASE WHEN i.asn = 0 THEN 'unknown' ELSE 'AS' || i.asn END,
		       `+holderLabel+`,
		       COUNT(DISTINCT r.tracker_id), COUNT(DISTINCT r.ip)
		FROM ip_records r
		`+recordInfoJoin+`
		`+listedScope+`
		GROUP BY i.asn
		ORDER BY COUNT(DISTINCT r.tracker_id) DESC, COUNT(DISTINCT r.ip) DESC
		LIMIT ?`, limit)
}

// ByRIR summarises active addresses per allocating registry.
func (s *Store) ByRIR(ctx context.Context) ([]NetworkStat, error) {
	return s.networkStats(ctx, `
		SELECT CASE WHEN i.rir = '' THEN 'unknown' ELSE i.rir END, '',
		       COUNT(DISTINCT r.tracker_id), COUNT(DISTINCT r.ip)
		FROM ip_records r
		`+recordInfoJoin+`
		`+listedScope+`
		GROUP BY i.rir
		ORDER BY COUNT(DISTINCT r.tracker_id) DESC`)
}

// ByCountry summarises active addresses per country.
func (s *Store) ByCountry(ctx context.Context, limit int) ([]NetworkStat, error) {
	if limit <= 0 || limit > 500 {
		limit = 30
	}
	return s.networkStats(ctx, `
		SELECT CASE WHEN i.country = '' THEN 'unknown' ELSE i.country END, '',
		       COUNT(DISTINCT r.tracker_id), COUNT(DISTINCT r.ip)
		FROM ip_records r
		`+recordInfoJoin+`
		`+listedScope+`
		GROUP BY i.country
		ORDER BY COUNT(DISTINCT r.tracker_id) DESC
		LIMIT ?`, limit)
}

func (s *Store) networkStats(ctx context.Context, q string, args ...any) ([]NetworkStat, error) {
	return queryAll(ctx, s, func(sc scanner) (NetworkStat, error) {
		var n NetworkStat
		err := sc.Scan(&n.Key, &n.Label, &n.Trackers, &n.IPs)
		return n, err
	}, q, args...)
}

// EnrichmentCoverage reports how many active addresses have been enriched.
type EnrichmentCoverage struct {
	ActiveIPs int `json:"active_ips"`
	Enriched  int `json:"enriched"`
	WithASN   int `json:"with_asn"`
}

// Coverage reports enrichment progress for the dashboard.
func (s *Store) Coverage(ctx context.Context) (EnrichmentCoverage, error) {
	var c EnrichmentCoverage
	err := s.db.QueryRowContext(ctx, `
		SELECT (`+activeIPCount+`),
		       (SELECT COUNT(DISTINCT r.ip) FROM ip_records r JOIN ip_info i ON i.ip = r.ip WHERE r.active = 1),
		       (SELECT COUNT(DISTINCT r.ip) FROM ip_records r JOIN ip_info i ON i.ip = r.ip WHERE r.active = 1 AND i.asn != 0)`).
		Scan(&c.ActiveIPs, &c.Enriched, &c.WithASN)
	return c, err
}

// NetworkRef is a distinct network a tracker's addresses sit in.
type NetworkRef struct {
	ASN     int    `json:"asn,omitempty"`
	Holder  string `json:"holder,omitempty"`
	RIR     string `json:"rir,omitempty"`
	Country string `json:"country,omitempty"`
}

// TrackerNetworks returns the distinct networks behind each tracker's active
// addresses, keyed by tracker id.
func (s *Store) TrackerNetworks(ctx context.Context) (map[int64][]NetworkRef, error) {
	out := map[int64][]NetworkRef{}
	err := s.eachRow(ctx, `
		SELECT DISTINCT r.tracker_id, i.asn,
		       `+holderLabel+`,
		       i.rir, i.country
		FROM ip_records r
		`+recordInfoJoin+`
		WHERE r.active = 1
		ORDER BY r.tracker_id, i.asn`, nil, func(sc scanner) error {
		var (
			id  int64
			ref NetworkRef
		)
		if err := sc.Scan(&id, &ref.ASN, &ref.Holder, &ref.RIR, &ref.Country); err != nil {
			return err
		}
		out[id] = append(out[id], ref)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
