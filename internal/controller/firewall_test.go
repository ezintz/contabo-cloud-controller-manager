package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/cloudfirewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/kubetest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// ports is a cluster, a Contabo with a firewall somebody else manages, and the
// controller's firewall part. It uses play's clock and record of events.
type ports struct {
	*play
	theirs  string
	before  contabo.FirewallResponse
	options FirewallOptions
	c       *Firewall
	wait    time.Duration // until the next step is due
}

var asks = map[string]string{firewall.Annotation: "true"}

func writeLogin(t *testing.T, dir string) {
	t.Helper()
	for name, value := range map[string]string{
		power.FileClientID: fakeapi.ClientID, power.FileClientSecret: fakeapi.ClientSecret,
		power.FileAPIUser: fakeapi.FirewallUser, power.FileAPIPassword: fakeapi.FirewallPassword,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func startPorts(t *testing.T) *ports {
	p := &ports{play: &play{t: t, now: time.Now().Truncate(time.Second)}}
	p.cluster = kubetest.New(t, p.now, "a", "b", "c")
	fake, url := fakeapitest.Serve(t, p.clock)
	p.fake = fake
	servers := map[string]fence.Server{}
	for i, name := range []string{"a", "b", "c"} {
		address := fmt.Sprintf("192.0.2.%d", i+1)
		servers[name] = fence.Server{InstanceID: firstID + int64(i), Address: netip.MustParseAddr(address)}
		fake.AddInstance(firstID+int64(i), address)
	}
	p.theirs = fake.AddFirewall("by-hand", "by hand", []contabo.FirewallRuleRequest{fakeapi.Rule("tcp", []string{"6443", "50000"}, "198.51.100.1/32")}, firstID, firstID+1, firstID+2)
	p.before = p.fake.Firewalls()[0]
	dir := t.TempDir()
	writeLogin(t, dir)
	p.options = FirewallOptions{
		Config: firewall.Config{Enforce: true, Name: "ingress", Cluster: "prod", Servers: servers,
			Allow: []firewall.Ports{{Protocol: "tcp", First: 443, Last: 443}, {Protocol: "tcp", First: 8000, Last: 8100}}, CloseDelay: 5 * time.Minute, CompareEvery: 5 * time.Minute},
		Backend: &cloudfirewall.FromFiles{Dir: dir, Timeout: 2 * time.Second, Options: contabo.Options{BaseURL: url, TokenURL: url + fakeapi.TokenPath, MaxAttempts: 1}},
		Client:  p.cluster.Interface, Events: p, Metrics: NewFirewallMetrics(false), Now: p.clock,
	}
	p.lead()
	return p
}

func (p *ports) lead() { p.c = NewFirewall(p.options) }

// steps goes on for some time, as Run would without the bell.
func (p *ports) steps(d time.Duration) {
	p.t.Helper()
	for end := p.clock().Add(d); p.clock().Before(end); {
		again, _ := p.c.Step(p.t.Context())
		if again < firewallPause || again > p.options.Config.CompareEvery {
			p.t.Fatalf("the next step is due in %s", again)
		}
		p.wait = again
		p.pass(min(again, end.Sub(p.clock())))
	}
}

// ours is the controller's firewall, or nil.
func (p *ports) ours() *contabo.FirewallResponse {
	for _, f := range p.fake.Firewalls() {
		if f.Name == "ingress" {
			return &f
		}
	}
	return nil
}

func (p *ports) open() string {
	f := p.ours()
	if f == nil {
		return "no firewall"
	}
	var all []string
	for _, r := range f.Rules.Inbound {
		if r.Action == contabo.FirewallRuleResponseActionAccept {
			all = append(all, fmt.Sprintf("%s %s from %s", r.Protocol, strings.Join(r.DestPorts, ","), strings.Join(append(*r.SrcCidr.Ipv4, *r.SrcCidr.Ipv6...), ",")))
		}
	}
	slices.Sort(all)
	return strings.Join(all, "; ")
}

func (p *ports) expect(want string) {
	p.t.Helper()
	if got := p.open(); got != want {
		p.t.Fatalf("open %q, want %q\n%v\n%s", got, want, p.events, strings.Join(p.texts, "\n"))
	}
	for _, f := range p.fake.Firewalls() {
		if f.FirewallId == p.theirs && fmt.Sprint(f.Rules, f.Description, f.Status, len(f.Instances)) != fmt.Sprint(p.before.Rules, p.before.Description, p.before.Status, len(p.before.Instances)) {
			p.t.Fatalf("somebody else's firewall was changed: %+v", f)
		}
	}
}

func (p *ports) changes() (n int) {
	for _, operation := range []string{"createFirewall", "putFirewall", "patchFirewall", "assignInstanceFirewall"} {
		n += p.fake.Calls(operation)
	}
	return n
}

func (p *ports) metric(line string) {
	p.t.Helper()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(p.options.Metrics)
	answer := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/", nil))
	if text := answer.Body.String(); !strings.Contains(text, "\ncontabo_ccm_firewall_"+line+"\n") {
		p.t.Errorf("the metrics have no line %s:\n%s", line, text)
	}
}

const https = "tcp 443 from 0.0.0.0/0"

func TestFirewallWholeLife(t *testing.T) {
	p := startPorts(t)
	p.cluster.Service("vpn", nil, nil, 443)
	p.steps(20 * time.Minute)
	if p.changes() != 0 || len(p.events) != 0 {
		t.Fatalf("nobody asks: %v", p.events)
	}

	p.cluster.Service("shop", asks, nil, 443, 6443)
	p.steps(30 * time.Second)
	p.expect(https)
	for _, want := range []string{"FirewallPortRefused shop", "FirewallOpening shop", "FirewallServerAssigned a", "FirewallServerAssigned c"} {
		if !slices.Contains(p.events, want) {
			t.Errorf("there is no event %q: %v", want, p.events)
		}
	}
	p.metric(`refused{namespace="default",port="6443",protocol="TCP",reason="not-allowed",service="shop"} 1`)
	p.metric(`server{node="b",state="in-effect"} 1`)
	p.metric(`openings{state="open"} 1`)
	p.metric(`steps_left 0`)
	p.metric(`actions_total{action="assign",result="done"} 3`)

	// The answers come in another order every time, and nothing is written for it.
	done := p.changes()
	p.steps(2 * time.Hour)
	if p.changes() != done {
		t.Errorf("%d changes without a reason", p.changes()-done)
	}

	p.cluster.Service("shop", asks, func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"10.0.0.0/8"} }, 443)
	p.steps(10 * time.Second)
	p.expect("tcp 443 from 0.0.0.0/0,10.0.0.0/8")
	p.steps(6 * time.Minute)
	p.expect("tcp 443 from 10.0.0.0/8")

	// Without the annotation it asks no more, as if it were deleted.
	p.cluster.Service("shop", nil, nil, 443)
	p.steps(4 * time.Minute)
	p.expect("tcp 443 from 10.0.0.0/8")
	p.steps(2 * time.Minute)
	p.expect("")
	if f := p.ours(); f == nil || len(f.Instances) != 3 {
		t.Errorf("the firewall and its servers have to stay: %+v", f)
	}
}

func TestFirewallServiceIsDeletedAndMadeAgain(t *testing.T) {
	p := startPorts(t)
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(30 * time.Second)
	done := p.changes()
	p.cluster.DeleteService("shop")
	p.steps(4 * time.Minute)
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(20 * time.Minute)
	p.expect(https)
	if p.changes() != done {
		t.Errorf("%d changes for a Service that was away for 4 minutes", p.changes()-done)
	}

	// Another copy leads after four of the five minutes, and waits five of its own.
	p.cluster.DeleteService("shop")
	p.steps(4 * time.Minute)
	p.lead()
	p.steps(4 * time.Minute)
	p.expect(https)
	p.steps(2 * time.Minute)
	p.expect("")
}

func TestFirewallWithoutKubernetes(t *testing.T) {
	p := startPorts(t)
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(30 * time.Second)
	done := p.changes()
	p.options.Client = p.cluster.Through(func(r *http.Request) error { return errors.New("no route to host") })
	p.lead()
	p.cluster.DeleteService("shop")
	p.steps(time.Hour)
	p.expect(https)
	if p.changes() != done {
		t.Error("something was changed")
	}
	p.metric(`problem{reason="services"} 1`)
	p.options.Client = p.cluster.Interface
	p.lead()
	p.steps(4 * time.Minute)
	p.expect(https)
}

func TestFirewallWhenContaboFails(t *testing.T) {
	for name, test := range map[string]struct {
		operation string
		fault     fakeapi.Fault
		problem   firewall.ProblemKind
	}{
		"list fails":        {"retrieveFirewallList", fakeapi.Fault{Status: 500}, firewall.ProblemContabo},
		"too many requests": {"retrieveFirewallList", fakeapi.Fault{Status: 429, RetryAfter: "60"}, firewall.ProblemContabo},
		"login fails":       {"loginFirewall", fakeapi.Fault{Status: 503}, firewall.ProblemContabo},
		"login refused":     {"loginFirewall", fakeapi.Fault{Status: 401}, firewall.ProblemLogin},
		"no right":          {"retrieveFirewallList", fakeapi.Fault{Status: 403}, firewall.ProblemLogin},
		"write fails":       {"putFirewall", fakeapi.Fault{Status: 500}, firewall.ProblemContabo},
		"no right to write": {"putFirewall", fakeapi.Fault{Status: 403}, firewall.ProblemLogin},
	} {
		t.Run(name, func(t *testing.T) {
			p := startPorts(t)
			p.cluster.Service("shop", asks, nil, 443)
			p.steps(time.Minute)
			// A new login, as after the end of the old one.
			backend := p.options.Backend.(*cloudfirewall.FromFiles)
			p.options.Backend = &cloudfirewall.FromFiles{Dir: backend.Dir, Options: backend.Options, Timeout: backend.Timeout}
			p.lead()
			p.fake.Break(test.operation, test.fault)
			calls := p.fake.Calls(test.operation)
			p.cluster.Service("shop", asks, nil, 8000)
			p.steps(time.Hour)
			p.expect(https)
			if n := p.fake.Calls(test.operation) - calls; n < 10 || n > 20 {
				t.Errorf("%d tries in an hour", n)
			}
			p.metric(fmt.Sprintf("problem{reason=%q} 1", test.problem))
			if !slices.Contains(p.events, "FirewallNotChanged shop") {
				t.Errorf("nobody is told: %v", p.events)
			}
			for _, text := range p.texts {
				if strings.Contains(text, fakeapi.FirewallPassword) || strings.Contains(text, fakeapi.FirewallUser) {
					t.Errorf("a secret is in %q", text)
				}
			}
			if told := len(p.events); told > 15 {
				t.Errorf("%d events in an hour: %v", told, p.events)
			}

			p.fake.Break(test.operation, fakeapi.Fault{})
			p.steps(6 * time.Minute)
			if !strings.Contains(p.open(), "8000") {
				t.Errorf("not opened after it works again: %s", p.open())
			}
		})
	}
}

// The gateway answers with an error and the create works all the same. No second
// firewall may come of it.
func TestFirewallCreateThatWorkedInSecret(t *testing.T) {
	p := startPorts(t)
	p.fake.Break("createFirewall", fakeapi.Fault{Status: 504, Acts: true, Times: 1})
	p.fake.Break("assignInstanceFirewall", fakeapi.Fault{Status: 504, Acts: true, Times: 1})
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(10 * time.Minute)
	p.expect(https)
	if len(p.fake.Firewalls()) != 2 || len(p.ours().Instances) != 3 {
		t.Errorf("firewalls: %+v", p.fake.Firewalls())
	}
}

func TestFirewallWithoutLogin(t *testing.T) {
	p := startPorts(t)
	dir := t.TempDir()
	p.options.Backend.(*cloudfirewall.FromFiles).Dir = dir
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(10 * time.Minute)
	if p.fake.Calls("loginFirewall") != 0 || p.changes() != 0 {
		t.Error("Contabo was called without a login")
	}
	p.metric(`problem{reason="login"} 1`)
	if !slices.Contains(p.events, "FirewallNotChanged shop") {
		t.Errorf("nobody is told: %v", p.events)
	}
	writeLogin(t, dir)
	p.steps(2 * time.Minute)
	p.expect(https)
}

func TestFirewallDryRun(t *testing.T) {
	p := startPorts(t)
	p.options.Config.Enforce = false
	p.options.Metrics = NewFirewallMetrics(true)
	p.lead()
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(20 * time.Minute)
	if p.changes() != 0 {
		t.Fatal("a dry run changed something")
	}
	for _, want := range []string{"FirewallDryRun shop", "FirewallDryRun a", "FirewallDryRun b", "FirewallDryRun c"} {
		if !slices.Contains(p.events, want) {
			t.Errorf("there is no event %q: %v", want, p.events)
		}
	}
	p.metric("dry_run 1")
	p.metric("steps_left 4")
}

func TestFirewallServerWithoutAnother(t *testing.T) {
	p := startPorts(t)
	p.fake.TakeOff(p.theirs, firstID)
	p.before = p.fake.Firewalls()[0]
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(time.Hour)
	p.expect(https)
	if f := p.ours(); len(f.Instances) != 2 || slices.ContainsFunc(f.Instances, func(i contabo.InstanceDetails) bool { return i.InstanceId == firstID }) {
		t.Errorf("on the firewall: %+v", f.Instances)
	}
	p.metric(`server{node="a",state="no-other-firewall"} 1`)
	if !slices.Contains(p.events, "FirewallNotAssigned a") {
		t.Errorf("nobody is told: %v", p.events)
	}
}

func TestFirewallServerFails(t *testing.T) {
	p := startPorts(t)
	p.cluster.Service("shop", asks, nil, 443)
	p.steps(time.Minute)
	p.fake.Stick(p.ours().FirewallId, firstID, contabo.ErrorProcessing)
	p.steps(10 * time.Minute)
	p.metric(`server{node="a",state="failed"} 1`)
	if !slices.Contains(p.events, "FirewallNotInEffect a") {
		t.Errorf("nobody is told: %v", p.events)
	}
}

func TestFirewallTranslation(t *testing.T) {
	p := startPorts(t)
	p.cluster.Service("shop", map[string]string{firewall.Annotation: "true", corev1.AnnotationLoadBalancerSourceRangesKey: "10.0.0.0/8, 198.51.100.0/24"},
		func(s *corev1.Service) {
			s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "quic", Port: 443, Protocol: corev1.ProtocolUDP})
		}, 443)
	p.cluster.Service("quiet", nil, nil, 80)
	found, err := p.c.services(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("got %+v, %v", found, err)
	}
	s := found[0]
	if s.Name != "shop" || s.UID == "" || !s.LoadBalancer || !s.IPv4 || s.IPv6 || s.Deleting || fmt.Sprint(s.Ports) != "[{TCP 443} {UDP 443}]" || len(s.Senders) != 2 {
		t.Errorf("got %+v", s)
	}
}

// The real loop with its watch and the real clock.
func TestFirewallReactsToChanges(t *testing.T) {
	p := startPorts(t)
	p.options.Now = time.Now
	p.options.Events = recorder(make(chan string, 1000))
	p.lead()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); p.c.Run(ctx) }()
	time.Sleep(4 * time.Second) // it now waits for five minutes, unless something changes
	p.cluster.Service("shop", asks, nil, 443)
	for end := time.Now().Add(30 * time.Second); p.open() != https; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the Service was not noticed")
		}
	}
	stop()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Error("it does not end")
	}
}

type panics struct {
	cloudfirewall.Backend
	calls chan struct{}
}

func (b panics) List(context.Context) ([]firewall.Firewall, error) {
	b.calls <- struct{}{}
	panic("a mistake")
}

// A mistake in this part must not end the process that watches over lost nodes.
func TestFirewallSurvivesItsOwnMistakes(t *testing.T) {
	p := startPorts(t)
	p.options.Backend = panics{calls: make(chan struct{}, 10)}
	p.lead()
	again, failed := p.c.safely(t.Context())
	if !failed || again != p.options.Config.CompareEvery {
		t.Errorf("again in %s", again)
	}
	p.metric(`actions_total{action="step",result="panic"} 1`)
}

// While every call of the firewall part hangs, a whole fence goes through, in the
// same number of steps.
func TestFenceDoesNotWaitForTheFirewall(t *testing.T) {
	fenceSteps := func(hang bool) (steps int) {
		p := start(t)
		if hang {
			slow := startPorts(t)
			slow.fake.Break("loginFirewall", fakeapi.Fault{Delay: time.Hour})
			slow.options.Now, slow.options.Events = time.Now, recorder(make(chan string, 1000))
			slow.options.Backend.(*cloudfirewall.FromFiles).Timeout = time.Hour
			slow.cluster.Service("shop", asks, nil, 443)
			slow.lead()
			ctx, stop := context.WithCancel(t.Context())
			ended := make(chan struct{})
			go func() { defer close(ended); slow.c.Run(ctx) }()
			defer func() { stop(); <-ended }()
			for end := time.Now().Add(20 * time.Second); slow.fake.Calls("loginFirewall") == 0; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the firewall part never called Contabo")
				}
			}
			defer func() {
				if slow.fake.Calls("retrieveFirewallList") != 0 {
					t.Error("the firewall part did not hang")
				}
			}()
		}
		p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
		for ; !p.tainted("a"); steps++ {
			if steps > 50 {
				t.Fatalf("no fence: %v", p.events)
			}
			p.step()
		}
		return steps
	}
	if alone, beside := fenceSteps(false), fenceSteps(true); alone != beside {
		t.Errorf("a fence takes %d steps alone and %d beside a firewall part that hangs", alone, beside)
	}
}
