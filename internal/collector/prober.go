package collector

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/pawal/torrent-tracker/internal/bep34"
	"github.com/pawal/torrent-tracker/internal/prober"
	"github.com/pawal/torrent-tracker/internal/resolver"
	"github.com/pawal/torrent-tracker/internal/store"
)

// Checker is the seam over the network, so tests need no sockets.
type Checker interface {
	Probe(ctx context.Context, t prober.Target) prober.Result
}

// Prober checks whether the tracked names still answer the tracker protocol.
// It works per (endpoint, address), the same grain as enrichment, so a name
// serving on three of its four addresses is visible as exactly that.
type Prober struct {
	Store    *store.Store
	Probe    Checker
	Resolver resolver.Resolver
	Log      *slog.Logger

	// Concurrency bounds simultaneous trackers. Defaults to 8.
	Concurrency int
	// Fanout bounds simultaneous probes within one tracker. Defaults to 4:
	// enough that many addresses do not drag out a pass, few enough to stay
	// polite to the one host serving them.
	Fanout int
	// MissThreshold is the consecutive failures needed to call an endpoint
	// dead. Defaults to 2.
	MissThreshold int
	// SamplePerFamily caps how many addresses of a rolling family are probed.
	// Defaults to 2; the rest are interchangeable and gone by next round.
	SamplePerFamily int
	// Retention is how long closed probe intervals are kept. Defaults to 90
	// days, three times the month the UI draws.
	Retention time.Duration
	// Now is overridable for tests.
	Now func() time.Time
}

// ProbeSummary reports what one probing pass did.
type ProbeSummary struct {
	Trackers int
	Probes   int
	Live     int
	Partial  int
	Dead     int
	Unknown  int
	Changes  int
	Duration time.Duration
}

func (p *Prober) now() time.Time           { return nowOr(p.Now) }
func (p *Prober) log() *slog.Logger        { return logOr(p.Log) }
func (p *Prober) concurrency() int         { return orDefault(p.Concurrency, 8) }
func (p *Prober) fanout() int              { return orDefault(p.Fanout, 4) }
func (p *Prober) missThreshold() int       { return orDefault(p.MissThreshold, 2) }
func (p *Prober) samplePerFamily() int     { return orDefault(p.SamplePerFamily, 2) }
func (p *Prober) retention() time.Duration { return orDefault(p.Retention, 90*24*time.Hour) }

func (p *Prober) probe() Checker {
	if p.Probe != nil {
		return p.Probe
	}
	return &prober.Prober{}
}

// RunOnce probes every enabled tracker that has an announce endpoint.
func (p *Prober) RunOnce(ctx context.Context) (ProbeSummary, error) {
	start := p.now()

	targets, err := p.Store.ProbeTargets(ctx)
	if err != nil {
		return ProbeSummary{}, err
	}
	sum := ProbeSummary{Trackers: len(targets)}
	if len(targets) == 0 {
		return sum, nil
	}

	type outcome struct {
		name    string
		reach   store.Reach
		probes  int
		changed bool
		err     error
	}
	results := pool(ctx, p.concurrency(), targets, func(t store.ProbeTarget) outcome {
		reach, n, changed, err := p.probeOne(ctx, t)
		return outcome{t.Tracker.Name, reach, n, changed, err}
	})
	for _, got := range results {
		if got.err != nil {
			if ctx.Err() == nil {
				p.log().Error("probe failed", "tracker", got.name, "err", got.err)
			}
			sum.Unknown++
			continue
		}
		sum.Probes += got.probes
		switch got.reach {
		case store.ReachLive:
			sum.Live++
		case store.ReachPartial:
			sum.Partial++
		case store.ReachDead:
			sum.Dead++
		default:
			sum.Unknown++
		}
		if got.changed {
			sum.Changes++
		}
	}

	if n, err := p.Store.PruneProbeHistory(ctx, p.now().Add(-p.retention())); err != nil {
		p.log().Error("prune probe history", "err", err)
	} else if n > 0 {
		p.log().Info("pruned probe history", "rows", n)
	}

	sum.Duration = p.now().Sub(start)
	p.log().Info("probing finished",
		"trackers", sum.Trackers, "probes", sum.Probes, "live", sum.Live,
		"partial", sum.Partial, "dead", sum.Dead, "unknown", sum.Unknown,
		"changes", sum.Changes, "duration", sum.Duration.Round(time.Millisecond))
	return sum, nil
}

// Run probes immediately, then every interval until ctx is cancelled.
func (p *Prober) Run(ctx context.Context, interval time.Duration) error {
	return every(ctx, orDefault(interval, 6*time.Hour), func() {
		if _, err := p.RunOnce(ctx); err != nil && ctx.Err() == nil {
			p.log().Error("probing run failed", "err", err)
		}
	})
}

// probeOne probes every endpoint of one tracker on every address it has, then
// rolls the results up to a single verdict for the name.
func (p *Prober) probeOne(ctx context.Context, t store.ProbeTarget) (store.Reach, int, bool, error) {
	previous, err := p.Store.ProbesFor(ctx, t.Tracker.ID)
	if err != nil {
		return "", 0, false, err
	}
	prev := make(map[probeKey]store.Probe, len(previous))
	for _, pr := range previous {
		prev[probeKey{pr.EndpointID, pr.IP}] = pr
	}

	addrs := p.addresses(ctx, t)
	streaks := endpointStreaks(previous)
	now := p.now()
	threshold := p.missThreshold()

	ids := make([]int64, 0, len(t.Endpoints))
	jobs := make([]probeJob, 0, len(t.Endpoints)*len(addrs))
	for _, ep := range t.Endpoints {
		ids = append(ids, ep.ID)
		for _, ip := range addrs {
			jobs = append(jobs, probeJob{
				key: probeKey{ep.ID, ip},
				target: prober.Target{
					Host: t.Tracker.Name, IP: ip, Scheme: ep.Scheme, Port: ep.Port, Path: ep.Path,
				},
				streak: streaks[ep.ID],
			})
		}
	}

	probes, err := p.runJobs(ctx, jobs, prev, now, threshold)
	if err != nil {
		return "", 0, false, err
	}

	retired, err := p.preferences(ctx, t, addrs, probes)
	if err != nil {
		return "", 0, false, err
	}
	if len(retired) > 0 {
		ids = slices.DeleteFunc(ids, func(id int64) bool { return retired[id] })
		probes = slices.DeleteFunc(probes, func(pr store.Probe) bool { return retired[pr.EndpointID] })
	}

	if err := p.Store.PutProbes(ctx, ids, probes, now); err != nil {
		return "", 0, false, err
	}
	reach := store.RollUp(probes)
	_, changed, err := p.Store.SetReach(ctx, t.Tracker.ID, reach, summarise(t.Endpoints, probes), now)
	if err != nil {
		return reach, len(probes), false, err
	}
	if changed {
		p.log().Info("reachability changed", "tracker", t.Tracker.Name, "reach", reach)
	}
	return reach, len(probes), changed, nil
}

// announcePath is what a discovered endpoint is assumed to serve: BEP 34
// advertises a port and no path.
const announcePath = "/announce"

// preferences settles the TCP ports a name advertises in DNS. The record does
// not say whether the port speaks HTTP or HTTPS, so the scheme is probed rather
// than guessed: whichever answers is adopted, and an endpoint dead on a port
// answering under no scheme is retired. Returns what it retired.
func (p *Prober) preferences(ctx context.Context, t store.ProbeTarget, addrs []string,
	probes []store.Probe,
) (map[int64]bool, error) {
	ports := tcpPreferences(t.Tracker.BEP34)
	if len(ports) == 0 || len(addrs) == 0 {
		return nil, nil
	}
	byEndpoint := map[int64][]store.Probe{}
	for _, pr := range probes {
		byEndpoint[pr.EndpointID] = append(byEndpoint[pr.EndpointID], pr)
	}
	reach := func(ep store.Endpoint) store.Reach { return store.RollUp(byEndpoint[ep.ID]) }

	var retired map[int64]bool
	left := len(t.Endpoints)
	for _, port := range ports {
		at := endpointsOn(t.Endpoints, port)
		// A preference already met needs no exploring.
		if slices.ContainsFunc(at, func(ep store.Endpoint) bool { return reach(ep).Answers() }) {
			continue
		}
		if err := p.adopt(ctx, t, port, at, addrs[0]); err != nil {
			return retired, err
		}
		for _, ep := range at {
			// Retiring the last endpoint would drop the name out of probing,
			// and unknown is a worse answer than dead.
			if left <= 1 || reach(ep) != store.ReachDead {
				continue
			}
			if err := p.Store.RetireEndpoint(ctx, ep.ID, p.now()); err != nil {
				return retired, err
			}
			p.log().Info("retired an endpoint the host advertises and does not serve",
				"tracker", t.Tracker.Name, "endpoint", ep.Label())
			if retired == nil {
				retired = map[int64]bool{}
			}
			retired[ep.ID] = true
			left--
		}
	}
	return retired, nil
}

// adopt probes the schemes an advertised port leaves open, taking on the first
// that answers.
func (p *Prober) adopt(ctx context.Context, t store.ProbeTarget, port int,
	at []store.Endpoint, ip string,
) error {
	for _, scheme := range schemesFor(port) {
		if slices.ContainsFunc(at, func(ep store.Endpoint) bool { return ep.Scheme == scheme }) {
			continue
		}
		res := p.probe().Probe(ctx, prober.Target{
			Host: t.Tracker.Name, IP: ip, Scheme: scheme, Port: port, Path: announcePath,
		})
		if res.State != prober.Live {
			continue
		}
		fresh, err := p.Store.AdoptEndpoint(ctx, t.Tracker.ID, scheme, port, announcePath, p.now())
		if err != nil {
			return err
		}
		if fresh {
			p.log().Info("adopted an endpoint advertised in DNS",
				"tracker", t.Tracker.Name, "endpoint", fmt.Sprintf("%s:%d", scheme, port))
		}
		return nil
	}
	return nil
}

// schemesFor orders the two readings of a TCP port. Convention picks which to
// try first; the probe picks which is adopted.
func schemesFor(port int) []string {
	if port == 443 || port == 8443 {
		return []string{"https", "http"}
	}
	return []string{"http", "https"}
}

// tcpPreferences lists the TCP ports a stored BEP 34 record advertises; the UDP
// ones are adopted at collection.
func tcpPreferences(record string) []int {
	if record == "" {
		return nil
	}
	var ports []int
	for _, pref := range bep34.Parse([]string{record}).Prefs {
		if pref.Proto == "tcp" {
			ports = append(ports, pref.Port)
		}
	}
	return ports
}

// endpointsOn is the endpoints a TCP preference could be describing.
func endpointsOn(eps []store.Endpoint, port int) []store.Endpoint {
	var out []store.Endpoint
	for _, ep := range eps {
		if ep.Port == port && (ep.Scheme == "http" || ep.Scheme == "https") {
			out = append(out, ep)
		}
	}
	return out
}

type probeKey struct {
	endpointID int64
	ip         string
}

// probeJob is one endpoint on one address, the grain a probe is made at.
type probeJob struct {
	key    probeKey
	target prober.Target
	// streak is the endpoint's consecutive-failure count, inherited by an
	// address probed for the first time.
	streak int
}

// endpointStreaks counts, per endpoint, the rounds it has failed on every
// address probed, so a name whose addresses churn faster than the threshold
// still accumulates: failing on ten addresses is ten failures.
//
// One answering address zeroes the streak, which is what keeps partial partial:
// only an endpoint answering nowhere passes a streak on.
func endpointStreaks(previous []store.Probe) map[int64]int {
	streak := map[int64]int{}
	answered := map[int64]bool{}
	for _, p := range previous {
		streak[p.EndpointID] = max(streak[p.EndpointID], p.MissCount)
		if p.MissCount == 0 {
			answered[p.EndpointID] = true
		}
	}
	for id := range answered {
		streak[id] = 0
	}
	return streak
}

// runJobs probes a tracker's endpoints and addresses a few at a time. Verdicts
// keep the order of the jobs, so the change feed reads the same way whichever
// probe finishes first.
func (p *Prober) runJobs(ctx context.Context, jobs []probeJob, prev map[probeKey]store.Probe,
	now time.Time, threshold int,
) ([]store.Probe, error) {
	probes := pool(ctx, p.fanout(), jobs, func(job probeJob) store.Probe {
		res := p.probe().Probe(ctx, job.target)
		before, seen := prev[job.key]
		return merge(job, res, before, seen, now, threshold)
	})

	// A cancelled pass measured only part of the name, and rolling that up
	// would read as an outage.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return probes, nil
}

// cgnat is the shared address space of RFC 6598, private in all but name.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// internal reports an address on this host or its own network. A name's owner
// chooses its addresses, so probing these would publish what listens there.
func internal(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	addr = addr.Unmap()
	return err != nil || !addr.IsGlobalUnicast() || addr.IsPrivate() || cgnat.Contains(addr)
}

// addresses lists what to probe: the tracked addresses, plus a sample from
// each rolling family, whose records hold a prefix rather than addresses.
func (p *Prober) addresses(ctx context.Context, t store.ProbeTarget) []string {
	addrs := slices.DeleteFunc(slices.Clone(t.Addrs), internal)
	if p.Resolver == nil {
		return addrs
	}
	for _, family := range t.Rolling {
		rr := resolver.TypeA
		if family == 6 {
			rr = resolver.TypeAAAA
		}
		got := slices.DeleteFunc(p.Resolver.Lookup(ctx, t.Tracker.Name, rr).Addrs, internal)
		if len(got) > p.samplePerFamily() {
			got = got[:p.samplePerFamily()]
		}
		addrs = append(addrs, got...)
	}
	return addrs
}

// merge folds a fresh attempt into the stored verdict. One failure the network
// could explain is not death: the threshold mirrors the rule that keeps a
// single absent A record from retiring an address. A reply that is not a
// tracker gets no such grace: it is an answer, not a lost packet.
func merge(job probeJob, res prober.Result, before store.Probe, seen bool,
	now time.Time, threshold int,
) store.Probe {
	ip := job.key.ip
	out := store.Probe{
		EndpointID: job.key.endpointID,
		IP:         ip,
		Family:     store.Family(ip),
		RTTms:      int(res.RTT.Milliseconds()),
		Since:      now,
		CheckedAt:  now,
		Signature:  res.Signature,
		Kind:       res.Kind,
		Server:     res.Server,
	}
	// A silent round says nothing about the software, so the last thing it did
	// disclose is kept rather than blanked.
	if out.Signature == "" && seen {
		out.Signature, out.Kind, out.Server = before.Signature, before.Kind, before.Server
	}

	switch res.State {
	case prober.Live:
		out.Result = store.ProbeLive
	case prober.Unknown:
		// The probe told us nothing, so keep believing the last thing it did
		// tell us. CheckedAt still moves, so the verdict visibly ages.
		out.Result = store.ProbeUnknown
		out.Reason = res.Reason
		out.MissCount = job.streak
		if seen {
			out.Result = before.Result
			out.MissCount = before.MissCount
		}
	default: // dead or unreachable: the attempt failed either way
		out.Reason = res.Reason
		out.Misses = 1
		// A first sighting starts from the endpoint's streak rather than at 1,
		// or a churning name resets its way out of every verdict.
		out.MissCount = job.streak + 1
		if seen {
			out.MissCount = before.MissCount + 1
		}
		switch {
		// An answer that is not a tracker settles it: only a failure the
		// network could explain gets the grace a lost packet deserves.
		case res.State == prober.Dead, out.MissCount >= threshold:
			out.Result = store.ProbeDead
		case seen && before.Result == store.ProbeLive:
			// Believed live until it misses again.
			out.Result = store.ProbeLive
		default:
			out.Result = store.ProbeUnknown
		}
	}

	if seen && before.Result == out.Result {
		out.Since = before.Since
		out.Misses += before.Misses
	}
	return out
}

// summarise renders the probe outcome for a change-feed entry, one clause per
// endpoint. Per-address transitions stay out of the feed: a rolling family
// would flood it.
func summarise(endpoints []store.Endpoint, probes []store.Probe) string {
	if len(probes) == 0 {
		return "nothing to probe"
	}

	byEndpoint := map[int64][]store.Probe{}
	for _, p := range probes {
		byEndpoint[p.EndpointID] = append(byEndpoint[p.EndpointID], p)
	}

	var (
		parts     []string
		answering int
		total     int
	)
	for _, ep := range endpoints {
		got := byEndpoint[ep.ID]
		if len(got) == 0 {
			continue
		}
		total++
		reach := store.RollUp(got)
		if reach.Answers() {
			answering++
		}
		parts = append(parts, ep.Label()+" "+describeEndpoint(reach, got))
	}
	if total == 0 {
		return "nothing to probe"
	}
	return fmt.Sprintf("%d of %d endpoints answer: %s", answering, total, strings.Join(parts, ", "))
}

func describeEndpoint(reach store.Reach, probes []store.Probe) string {
	switch reach {
	case store.ReachPartial:
		live := 0
		for _, p := range probes {
			if p.Result == store.ProbeLive {
				live++
			}
		}
		return fmt.Sprintf("live on %d of %d addresses", live, len(probes))
	case store.ReachDead:
		for _, p := range probes {
			if p.Reason != "" {
				return "dead (" + p.Reason + ")"
			}
		}
		return "dead"
	}
	return string(reach)
}
