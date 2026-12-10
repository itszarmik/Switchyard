package controlplane

import (
	"fmt"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/auth"
	"switchyard/internal/config"
)

// Sync triggers, the trigger label of switchyard_control_plane_syncs_total.
const (
	// TriggerStart is the full load at startup.
	TriggerStart = "start"
	// TriggerNotify is a sync woken by a notification, a reconnection of
	// the LISTEN connection, or a write on this replica.
	TriggerNotify = "notify"
	// TriggerPoll is the sync of every poll_interval.
	TriggerPoll = "poll"
	// TriggerFull is the full reload of every FullResyncInterval, which
	// replaces the database part, so that any divergence heals.
	TriggerFull = "full"
	// TriggerRegression is a full reload because the database's version
	// went back below the replica's (a restore or a failover).
	TriggerRegression = "regression"
)

// Sync results, the result label of switchyard_control_plane_syncs_total.
const (
	resultOK    = "ok"
	resultError = "error"
	// resultWrongInstallation is a read from a database whose
	// installation id differs from the one loaded at startup: refused.
	resultWrongInstallation = "wrong_installation"
)

// Reasons an entry of the database is skipped, the reason label of
// switchyard_control_plane_skipped_total.
const (
	// ReasonIDCollision is a tenant or key whose id the configuration
	// uses.
	ReasonIDCollision = "id_collision"
	// ReasonHashCollision is a key whose hash the configuration uses.
	ReasonHashCollision = "hash_collision"
	// ReasonDanglingPolicy is a tenant or key that names a policy the
	// configuration in force does not define.
	ReasonDanglingPolicy = "dangling_policy"
	// ReasonDanglingProfile is a tenant whose budget names a soft profile
	// the configuration in force does not define.
	ReasonDanglingProfile = "dangling_profile"
)

// Kinds of entries, the kind label of switchyard_control_plane_principals.
const (
	kindTenants = "tenants"
	kindKeys    = "keys"
)

// Metrics are the control plane's metrics. The zero value of a nil
// *Metrics records nothing.
type Metrics struct {
	version    prometheus.Gauge
	syncs      *prometheus.CounterVec
	lastSync   prometheus.Gauge
	principals *prometheus.GaugeVec
	skipped    *prometheus.CounterVec
	stale      prometheus.Counter
	// policySkipped counts the skipped database policies by policy
	// (an operator policy's id, or config.LabelTenantPolicy for every
	// tenant policy) and reason.
	policySkipped *prometheus.GaugeVec
	// policyDegraded counts the database policies compiled with a feature
	// off on this replica, by policy (bucketed as policySkipped) and
	// reason (feature_not_enabled).
	policyDegraded *prometheus.GaugeVec
	// gaugeMu guards the label sets the two policy gauges hold, so that an
	// update sets the new values and deletes only the stale series, never
	// leaving a window where a scrape reads them empty.
	gaugeMu       sync.Mutex
	skipSeries    map[[2]string]bool
	degradeSeries map[[2]string]bool
}

// NewMetrics registers the control plane's metrics on reg:
// switchyard_control_plane_version, _syncs_total{trigger,result},
// _last_sync_timestamp_seconds, _principals{source,kind},
// _skipped_total{reason} and _stale_rejections_total. They are registered
// whether or not the control plane is enabled, so dashboards see the
// configuration's principals either way.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	m := &Metrics{
		version: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "switchyard_control_plane_version",
			Help: "Highest control-plane version this replica's directory has applied (0 before any change, and with the control plane off).",
		}),
		syncs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "switchyard_control_plane_syncs_total",
			Help: "Control-plane syncs, by trigger (start, notify, poll, full or regression) and result (ok, error, or wrong_installation: refused, the database is another installation).",
		}, []string{"trigger", "result"}),
		lastSync: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "switchyard_control_plane_last_sync_timestamp_seconds",
			Help: "Unix time of the start of the last successful control-plane sync; its age is the directory's staleness.",
		}),
		principals: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "switchyard_control_plane_principals",
			Help: "Tenants and keys in the directory, by source (config or database) and kind (tenants or keys).",
		}, []string{"source", "kind"}),
		skipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "switchyard_control_plane_skipped_total",
			Help: "Database tenants and keys left out of the directory when they started being skipped, by reason (id_collision, hash_collision, dangling_policy or dangling_profile).",
		}, []string{"reason"}),
		stale: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "switchyard_control_plane_stale_rejections_total",
			Help: "Database keys refused because the directory was older than control_plane.max_staleness.",
		}),
		policySkipped: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "switchyard_policy_skipped",
			Help: "Database policies the directory in force skips, by policy (an operator policy's id, or tenant_policy for every tenant policy) and reason (id_collision, invalid_policy, bad_extends, dangling_tenant or unreadable). Tenants and keys that use one fail closed.",
		}, []string{"policy", "reason"}),
		policyDegraded: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "switchyard_policy_degraded",
			Help: "Database policies this replica compiles with a feature off because it does not run it (reason feature_not_enabled), by policy (an operator policy's id, or tenant_policy for every tenant policy).",
		}, []string{"policy", "reason"}),
	}
	for _, trigger := range []string{TriggerStart, TriggerNotify, TriggerPoll, TriggerFull, TriggerRegression} {
		for _, result := range []string{resultOK, resultError, resultWrongInstallation} {
			m.syncs.WithLabelValues(trigger, result)
		}
	}
	for _, reason := range []string{ReasonIDCollision, ReasonHashCollision, ReasonDanglingPolicy, ReasonDanglingProfile} {
		m.skipped.WithLabelValues(reason)
	}
	for _, source := range []string{auth.SourceConfig, auth.SourceDatabase} {
		for _, kind := range []string{kindTenants, kindKeys} {
			m.principals.WithLabelValues(source, kind)
		}
	}
	if reg == nil {
		return m, nil
	}
	for _, c := range []prometheus.Collector{m.version, m.syncs, m.lastSync, m.principals, m.skipped, m.stale, m.policySkipped, m.policyDegraded} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("controlplane: register metrics: %w", err)
		}
	}
	return m, nil
}

// sync counts a sync.
func (m *Metrics) sync(trigger string, ok bool) {
	if m == nil {
		return
	}
	result := resultOK
	if !ok {
		result = resultError
	}
	m.syncs.WithLabelValues(trigger, result).Inc()
}

// syncResult counts a sync with an explicit result.
func (m *Metrics) syncResult(trigger, result string) {
	if m != nil {
		m.syncs.WithLabelValues(trigger, result).Inc()
	}
}

// synced records the time of a successful sync, in Unix nanoseconds.
func (m *Metrics) synced(unixNano int64) {
	if m != nil {
		m.lastSync.Set(float64(unixNano) / 1e9)
	}
}

// staleRejection counts a key refused for staleness.
func (m *Metrics) staleRejection() {
	if m != nil {
		m.stale.Inc()
	}
}

// directory records what a new directory holds.
func (m *Metrics) directory(d *Directory) {
	if m == nil {
		return
	}
	m.version.Set(float64(d.version))
	m.principals.WithLabelValues(auth.SourceConfig, kindTenants).Set(float64(d.counts.configTenants))
	m.principals.WithLabelValues(auth.SourceConfig, kindKeys).Set(float64(d.counts.configKeys))
	m.principals.WithLabelValues(auth.SourceDatabase, kindTenants).Set(float64(d.counts.dbTenants))
	m.principals.WithLabelValues(auth.SourceDatabase, kindKeys).Set(float64(d.counts.dbKeys))
}

// skip counts an entry that started being skipped.
func (m *Metrics) skip(reason string) {
	if m != nil {
		m.skipped.WithLabelValues(reason).Inc()
	}
}

// ReasonFeatureNotEnabled is the reason of switchyard_policy_degraded.
const ReasonFeatureNotEnabled = "feature_not_enabled"

// setSeries sets g to the counts of want by labels, then deletes the
// series of have that want lacks, and returns want's labels.
func setSeries(g *prometheus.GaugeVec, have map[[2]string]bool, want map[[2]string]float64) map[[2]string]bool {
	next := make(map[[2]string]bool, len(want))
	for k, v := range want {
		g.WithLabelValues(k[0], k[1]).Set(v)
		next[k] = true
	}
	for k := range have {
		if !next[k] {
			g.DeleteLabelValues(k[0], k[1])
		}
	}
	return next
}

// policiesSkipped records the database policies the directory in force
// skips, by id and reason; tenant policies count under one label.
func (m *Metrics) policiesSkipped(skipped map[string]string) {
	if m == nil {
		return
	}
	want := map[[2]string]float64{}
	for id, reason := range skipped {
		want[[2]string{config.PolicyMetricLabel(id), reason}]++
	}
	m.gaugeMu.Lock()
	defer m.gaugeMu.Unlock()
	m.skipSeries = setSeries(m.policySkipped, m.skipSeries, want)
}

// policiesDegraded records the database policies compiled with a feature
// off on this replica.
func (m *Metrics) policiesDegraded(degraded map[string][]string) {
	if m == nil {
		return
	}
	want := map[[2]string]float64{}
	for id := range degraded {
		want[[2]string{config.PolicyMetricLabel(id), ReasonFeatureNotEnabled}]++
	}
	m.gaugeMu.Lock()
	defer m.gaugeMu.Unlock()
	m.degradeSeries = setSeries(m.policyDegraded, m.degradeSeries, want)
}
