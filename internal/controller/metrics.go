package controller

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/component-base/version"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// An alert is shown until it was absent for this long. It is left out of single
// decisions, such as the one that reads the server's status anew, and an alert
// that came and went with these would never last long enough to reach a person.
const alertHold = 2 * time.Minute

const metricPrefix = "contabo_ccm_"

var (
	descLeading = prometheus.NewDesc(metricPrefix+"leading",
		"1 on the copy that leads and acts, 0 on the others.", nil, nil)
	descDryRun = prometheus.NewDesc(metricPrefix+"dry_run",
		"1 while the controller only says what it would do.", nil, nil)
	descState = prometheus.NewDesc(metricPrefix+"fence_state",
		"How far the fence of a configured node has got: 1 for its present state, 0 for the others. Only from the copy that leads.",
		[]string{"node", "state"}, nil)
	descAlert = prometheus.NewDesc(metricPrefix+"alert",
		"1 while something needs a person, by reason. Stays for two minutes after it was last seen.",
		[]string{"reason", "node"}, nil)
	descNotFenced = prometheus.NewDesc(metricPrefix+"not_fenced",
		"1 while a node has been lost for the configured delay with a pod and its volume stuck on it, and its fence does not begin, by reason. Only from the copy that leads.",
		[]string{"node", "reason"}, nil)
	descLastStep = prometheus.NewDesc(metricPrefix+"last_step_timestamp_seconds",
		"When the copy that leads last looked at the cluster.", nil, nil)
	descCheck = prometheus.NewDesc(metricPrefix+"server_check",
		"What the last regular reading of a configured server showed: 1 for that result, 0 for the others. From every copy, also those that do not lead.",
		[]string{"node", "result"}, nil)
)

type alertKey struct {
	kind fence.AlertKind
	node string
}

// Metrics is a Prometheus collector. A copy that does not lead reports that and
// its own checks of the servers, and nothing else about the nodes: it would be
// out of date.
type Metrics struct {
	actions *prometheus.CounterVec
	calls   *prometheus.CounterVec
	seconds *prometheus.HistogramVec
	now     func() time.Time

	mu       sync.Mutex
	dryRun   bool
	leading  bool
	lastStep time.Time
	phases   map[string]fence.Phase
	alerts   map[alertKey]time.Time
	refused  map[string]fence.Refusal
	checks   map[string]CheckResult
}

// NewBuildInfo stands in for kubernetes_build_info, which the framework offers. That
// one is taken for the version of a part of Kubernetes: Prometheus' usual alert
// KubeVersionMismatch compares it with the cluster's.
func NewBuildInfo() prometheus.Collector {
	built := version.Get()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: metricPrefix + "build_info",
		Help:        "Always 1; the labels are the version of this program, its commit and the version of Go it was built with. From every copy.",
		ConstLabels: prometheus.Labels{"version": built.GitVersion, "commit": built.GitCommit, "go_version": built.GoVersion}})
	g.Set(1)
	return g
}

// NewMetrics takes the clock that decides when an alert is over; time.Now when
// nil.
func NewMetrics(dryRun bool, now func() time.Time) *Metrics {
	if now == nil {
		now = time.Now
	}
	return &Metrics{
		dryRun: dryRun, now: now, alerts: map[alertKey]time.Time{}, checks: map[string]CheckResult{},
		actions: prometheus.NewCounterVec(prometheus.CounterOpts{Name: metricPrefix + "actions_total",
			Help: "Steps of a fence, by result: done, failed (the stop), conflict or write-failed (the Node could not be changed, so nothing was done)."},
			[]string{"action", "result"}),
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{Name: metricPrefix + "contabo_calls_total",
			Help: "Readings of a server's status, by what was answered, and stops, by whether Contabo accepted them."},
			[]string{"call", "result"}),
		seconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: metricPrefix + "contabo_call_duration_seconds",
			Help: "How long a reading or a stop took, with login and repeated tries.", Buckets: []float64{.1, .25, .5, 1, 2.5, 5, 10, 15, 30}},
			[]string{"call"}),
	}
}

func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descLeading, descDryRun, descState, descAlert, descNotFenced, descLastStep, descCheck} {
		ch <- d
	}
	m.actions.Describe(ch)
	m.calls.Describe(ch)
	m.seconds.Describe(ch)
}

func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	m.actions.Collect(ch)
	m.calls.Collect(ch)
	m.seconds.Collect(ch)

	m.mu.Lock()
	defer m.mu.Unlock()
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	is := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	gauge(descLeading, is(m.leading))
	gauge(descDryRun, is(m.dryRun))
	for node, result := range m.checks {
		for _, r := range checkResults {
			gauge(descCheck, is(r == result), node, string(r))
		}
	}
	if !m.leading {
		return
	}
	if !m.lastStep.IsZero() {
		gauge(descLastStep, float64(m.lastStep.UnixMilli())/1000)
	}
	for node, phase := range m.phases {
		for _, p := range fence.Phases {
			gauge(descState, is(p == phase), node, string(p))
		}
	}
	for node, reason := range m.refused {
		gauge(descNotFenced, 1, node, string(reason))
	}
	for key, last := range m.alerts {
		if m.now().Sub(last) >= alertHold {
			delete(m.alerts, key)
			continue
		}
		gauge(descAlert, 1, string(key.kind), key.node)
	}
}

func (m *Metrics) lead(c fence.Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leading, m.dryRun = true, !c.Enforce
	m.phases, m.refused, m.alerts, m.lastStep = nil, nil, map[alertKey]time.Time{}, time.Time{}
}

func (m *Metrics) stopLeading() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leading = false
}

func (m *Metrics) step(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastStep = now
}

func (m *Metrics) see(phases map[string]fence.Phase, d fence.Decision, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phases, m.refused = phases, d.Refused
	for _, a := range d.Alerts {
		m.alerts[alertKey{a.Kind, a.Node}] = now
	}
}

func (m *Metrics) checked(node string, result CheckResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checks[node] = result
}

func (m *Metrics) acted(action fence.Action, result string) {
	m.actions.WithLabelValues(dashed(string(action)), result).Inc()
}

func (m *Metrics) read(state fence.PowerState, took time.Duration) {
	m.calls.WithLabelValues("status", dashed(string(state))).Inc()
	m.seconds.WithLabelValues("status").Observe(took.Seconds())
}

func (m *Metrics) stopped(accepted bool, took time.Duration) {
	result := "accepted"
	if !accepted {
		result = "failed"
	}
	m.calls.WithLabelValues("stop", result).Inc()
	m.seconds.WithLabelValues("stop").Observe(took.Seconds())
}
