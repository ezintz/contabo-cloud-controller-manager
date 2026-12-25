package controller

import (
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
)

const firewallPrefix = metricPrefix + "firewall_"

var (
	descFirewallDryRun = prometheus.NewDesc(firewallPrefix+"dry_run",
		"1 while the firewall controller only says what it would do. From every copy.", nil, nil)
	descFirewallRefused = prometheus.NewDesc(firewallPrefix+"refused",
		"1 for a port that a Service asks for and that is not opened, by reason. Port 0 is the whole Service.",
		[]string{"namespace", "service", "protocol", "port", "reason"}, nil)
	descFirewallProblem = prometheus.NewDesc(firewallPrefix+"problem",
		"1 while something keeps the firewall controller from its work or needs a person, by reason.", []string{"reason"}, nil)
	descFirewallServer = prometheus.NewDesc(firewallPrefix+"server",
		"How a configured server stands to the controller's firewall: 1 for its state, 0 for the others.", []string{"node", "state"}, nil)
	descFirewallOpenings = prometheus.NewDesc(firewallPrefix+"openings",
		"Openings, each a port for one range of senders: asked for by Services, open in the controller's firewall, and closing because nobody asks any more.",
		[]string{"state"}, nil)
	descFirewallSteps = prometheus.NewDesc(firewallPrefix+"steps_left",
		"Changes at Contabo until the firewall is as it should be. In a dry run they are never made.", nil, nil)
	descFirewallCompared = prometheus.NewDesc(firewallPrefix+"last_comparison_timestamp_seconds",
		"When Contabo's firewalls were last read and compared.", nil, nil)
)

// FirewallMetrics is a collector of its own, so that nothing the controller for lost
// nodes does can wait for this part. All but the dry run come only from the copy
// that leads.
type FirewallMetrics struct {
	dryRun  bool
	actions *prometheus.CounterVec

	mu       sync.Mutex
	leading  bool
	last     firewall.Decision // Servers and the numbers are those of the last comparison
	problems map[firewall.ProblemKind]bool
	failed   firewall.ProblemKind // of the last change, until one works or none is needed
	compared time.Time
}

// NewFirewallConfigError is there also while the firewall part is off, because a
// mistake in its configuration is what switches it off.
func NewFirewallConfigError(wrong bool) prometheus.Collector {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: firewallPrefix + "config_error",
		Help: "1 while the firewall section of the configuration has a mistake, which switches the firewall controller off. From every copy."})
	if wrong {
		g.Set(1)
	}
	return g
}

func NewFirewallMetrics(dryRun bool) *FirewallMetrics {
	return &FirewallMetrics{dryRun: dryRun, actions: prometheus.NewCounterVec(prometheus.CounterOpts{Name: firewallPrefix + "actions_total",
		Help: "Changes at Contabo's firewall, by result: done or failed; and steps that ended in a mistake of the program (panic)."},
		[]string{"action", "result"})}
}

func (m *FirewallMetrics) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descFirewallDryRun, descFirewallRefused, descFirewallProblem, descFirewallServer,
		descFirewallOpenings, descFirewallSteps, descFirewallCompared} {
		ch <- d
	}
	m.actions.Describe(ch)
}

func (m *FirewallMetrics) Collect(ch chan<- prometheus.Metric) {
	m.actions.Collect(ch)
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
	gauge(descFirewallDryRun, is(m.dryRun))
	if !m.leading {
		return
	}
	// A Service may list a port twice under two names of a wrong protocol.
	seen := map[[5]string]bool{}
	for _, r := range m.last.Refused {
		labels := [5]string{r.Service.Namespace, r.Service.Name, r.Protocol, strconv.Itoa(int(r.Port)), r.Reason}
		if !seen[labels] {
			seen[labels] = true
			gauge(descFirewallRefused, 1, labels[:]...)
		}
	}
	for kind := range m.problems {
		gauge(descFirewallProblem, 1, string(kind))
	}
	if m.compared.IsZero() {
		return
	}
	for node, server := range m.last.Servers {
		for _, state := range firewall.ServerStates {
			gauge(descFirewallServer, is(state == server.State), node, string(state))
		}
	}
	asked := map[firewall.Opening]bool{}
	for _, a := range m.last.Asking {
		for _, o := range a.Openings {
			asked[o] = true
		}
	}
	gauge(descFirewallOpenings, float64(len(asked)), "asked")
	gauge(descFirewallOpenings, float64(m.last.Open), "open")
	gauge(descFirewallOpenings, float64(m.last.Closing), "closing")
	gauge(descFirewallSteps, float64(m.last.Left))
	gauge(descFirewallCompared, float64(m.compared.UnixMilli())/1000)
}

func (m *FirewallMetrics) lead() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leading = true
}

func (m *FirewallMetrics) see(d firewall.Decision, compared bool, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.problems = map[firewall.ProblemKind]bool{}
	for _, p := range d.Problems {
		m.problems[p.Kind] = true
	}
	if d.Next == nil && compared {
		m.failed = ""
	}
	if m.failed != "" {
		m.problems[m.failed] = true
	}
	switch {
	case compared:
		m.last, m.compared = d, now
	case !m.problems[firewall.ProblemServices]:
		m.last.Asking, m.last.Refused = d.Asking, d.Refused
	}
}

// changed takes the kind of problem a change met, or "" when it worked.
func (m *FirewallMetrics) changed(failed firewall.ProblemKind) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failed = failed
	if failed != "" {
		m.problems[failed] = true
	}
}

func (m *FirewallMetrics) acted(action, result string) {
	m.actions.WithLabelValues(action, result).Inc()
}
