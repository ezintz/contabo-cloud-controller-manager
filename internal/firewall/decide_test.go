package firewall_test

import (
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
)

const (
	theirs = "theirs" // the id of the firewall a person manages
	ours   = "ours"
)

// world is a cluster and a Contabo account that do what each decision says. Its
// clock moves only when a test moves it.
type world struct {
	t         *testing.T
	in        firewall.Input
	services  []firewall.Service
	firewalls []firewall.Firewall
	blind     bool // Kubernetes does not list the Services
	down      bool // Contabo does not list the firewalls
	did       []string
	last      firewall.Decision
}

func address(i int64) netip.Addr { return netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i)) }

func onIt(ids ...int64) (all []firewall.OnFirewall) {
	for _, id := range ids {
		all = append(all, firewall.OnFirewall{InstanceID: id, Addresses: []netip.Addr{address(id)}, Status: "ok"})
	}
	return all
}

func ports(t *testing.T, texts ...string) (all []firewall.Ports) {
	t.Helper()
	for _, text := range texts {
		protocol, numbers, _ := strings.Cut(text, " ")
		p, err := firewall.ParsePorts(protocol, numbers)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p)
	}
	return all
}

// newWorld has the nodes a, b and c, whose servers 1, 2 and 3 are on a firewall
// somebody else manages.
func newWorld(t *testing.T) *world {
	w := &world{t: t}
	w.in = firewall.Input{Now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC), Config: firewall.Config{
		Enforce: true, Name: "ingress", Cluster: "prod", Allow: ports(t, "tcp 443", "udp 443", "tcp 8000-8100"),
		CloseDelay: 5 * time.Minute, CompareEvery: 5 * time.Minute, Servers: map[string]fence.Server{},
	}}
	for i, node := range []string{"a", "b", "c"} {
		w.in.Config.Servers[node] = fence.Server{InstanceID: int64(i + 1), Address: address(int64(i + 1))}
	}
	w.firewalls = []firewall.Firewall{{ID: theirs, Name: "by-hand", Description: "by hand", Active: true, Servers: onIt(1, 2, 3),
		Rules: []firewall.CloudRule{{Accept: true, Active: true, Protocol: "tcp", Ports: []string{"6443"}, Senders: []string{"198.51.100.1/32"}}}}}
	return w
}

func service(name string, change ...func(*firewall.Service)) firewall.Service {
	s := firewall.Service{Namespace: "web", Name: name, UID: name + "-1", Annotation: "true", LoadBalancer: true, IPv4: true,
		Ports: []firewall.ServicePort{{Protocol: "TCP", Port: 443}}}
	for _, one := range change {
		one(&s)
	}
	return s
}

func (w *world) firewall(id string) *firewall.Firewall {
	for i := range w.firewalls {
		if w.firewalls[i].ID == id {
			return &w.firewalls[i]
		}
	}
	return nil
}

// stored is how Contabo keeps rules: with one of its own at the end.
func stored(rules []firewall.Rule) (all []firewall.CloudRule) {
	for _, r := range rules {
		c := firewall.CloudRule{Accept: true, Active: true, Protocol: r.Protocol, Ports: r.Ports}
		for _, sender := range r.Senders {
			c.Senders = append(c.Senders, sender.String())
		}
		all = append(all, c)
	}
	return append(all, firewall.CloudRule{Active: true})
}

func (w *world) decide() firewall.Decision {
	in := w.in
	in.Services, in.ServicesKnown = w.services, !w.blind
	in.Firewalls, in.FirewallsKnown = w.firewalls, !w.blind && !w.down
	if w.blind {
		in.Services = nil
	}
	if w.down {
		in.Firewalls = w.firewalls[:1] // half a list, which nothing may be based on
	}
	w.last = firewall.Decide(in)
	w.in.Memory = w.last.Memory
	return w.last
}

// step asks once and does what was said.
func (w *world) step() bool {
	w.t.Helper()
	d := w.decide()
	if d.Next == nil {
		return false
	}
	s := *d.Next
	w.did = append(w.did, strings.TrimSpace(string(s.Action)+" "+s.Node))
	if s.Action != firewall.ActionCreate && s.FirewallID != ours {
		w.t.Fatalf("%s is about the firewall %q", s.Action, s.FirewallID)
	}
	switch s.Action {
	case firewall.ActionCreate:
		w.firewalls = append(w.firewalls, firewall.Firewall{ID: ours, Name: w.in.Config.Name, Description: firewall.Description(w.in.Config.Cluster), Active: true, Rules: stored(s.Rules)})
	case firewall.ActionWriteRules:
		w.firewall(ours).Rules = stored(s.Rules)
	case firewall.ActionActivate:
		w.firewall(ours).Active = true
	case firewall.ActionAssign:
		f := w.firewall(ours)
		f.Servers = append(f.Servers, onIt(w.in.Config.Servers[s.Node].InstanceID)...)
	}
	w.in.Memory.Took(s, true, w.in.Now)
	return true
}

// settle goes on until there is nothing to do.
func (w *world) settle() {
	w.t.Helper()
	for range 20 {
		if !w.step() {
			return
		}
	}
	w.t.Fatalf("no end: %v", w.did)
}

func (w *world) pass(d time.Duration) { w.in.Now = w.in.Now.Add(d) }

// open is what the controller's firewall accepts.
func (w *world) open() string {
	f := w.firewall(ours)
	if f == nil {
		return "no firewall"
	}
	var all []string
	for _, r := range f.Rules {
		if r.Accept {
			all = append(all, fmt.Sprintf("%s %s from %s", r.Protocol, strings.Join(r.Ports, ","), strings.Join(r.Senders, ",")))
		}
	}
	return strings.Join(all, "; ")
}

func (w *world) expect(want string) {
	w.t.Helper()
	if got := w.open(); got != want {
		w.t.Fatalf("open: %q, want %q; done %v", got, want, w.did)
	}
}

func (w *world) problem(kind firewall.ProblemKind) bool {
	return slices.ContainsFunc(w.last.Problems, func(p firewall.Problem) bool { return p.Kind == kind })
}

func (w *world) refusals() string {
	var all []string
	for _, r := range w.last.Refused {
		all = append(all, fmt.Sprintf("%s %d %s", r.Service.Name, r.Port, r.Reason))
	}
	return strings.Join(all, ", ")
}

const https = "tcp 443 from 0.0.0.0/0"

func TestOpensAndCloses(t *testing.T) {
	w := newWorld(t)
	w.settle()
	if len(w.did) != 0 {
		t.Fatalf("nobody asks: %v", w.did)
	}
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.expect(https)
	if got := strings.Join(w.did, ", "); got != "create, assign a, assign b, assign c" {
		t.Fatalf("done: %s", got)
	}
	if w.last.Left != 0 || w.last.Open != 1 || w.last.Servers["b"].State != firewall.ServerInEffect {
		t.Errorf("got %+v", w.last)
	}

	w.did, w.services = nil, nil
	w.settle()
	w.pass(4 * time.Minute)
	w.settle()
	w.expect(https)
	if w.last.Closing != 1 || w.last.Again != time.Minute {
		t.Errorf("closing %d, again in %s", w.last.Closing, w.last.Again)
	}
	w.pass(time.Minute)
	w.settle()
	w.expect("")
	w.pass(24 * time.Hour)
	w.settle()
	if got := strings.Join(w.did, ", "); got != "write-rules" || len(w.firewall(ours).Servers) != 3 {
		t.Errorf("done %s; the firewall has to stay with its servers", got)
	}
}

// A Service that is created again within the delay leaves no gap, and the wait
// starts anew the next time.
func TestCreatedAgain(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.did = nil
	for range 3 {
		w.services = nil
		w.settle()
		w.pass(4 * time.Minute)
		w.settle()
		w.services = []firewall.Service{service("shop")}
		w.settle()
		w.pass(4 * time.Minute)
	}
	w.expect(https)
	if len(w.did) != 0 {
		t.Errorf("done: %v", w.did)
	}
}

// A copy that starts knows nothing about how long nobody has asked. It closes later
// than the old one would have, never sooner.
func TestDelayAfterANewLeader(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.services = nil
	w.settle()
	w.pass(4 * time.Minute)
	w.in.Memory = firewall.Memory{}
	w.settle()
	w.pass(4*time.Minute + 59*time.Second)
	w.settle()
	w.expect(https)
	w.pass(time.Second)
	w.settle()
	w.expect("")
}

func TestDoubtChangesNothing(t *testing.T) {
	for name, doubt := range map[string]func(w *world){
		"Kubernetes lists no Services": func(w *world) { w.blind = true },
		"Contabo lists no firewalls":   func(w *world) { w.down = true },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.services = []firewall.Service{service("shop")}
			w.settle()
			w.did, w.services = nil, []firewall.Service{service("other", func(s *firewall.Service) { s.Ports[0].Port = 8000 })}
			doubt(w)
			for range 10 {
				w.settle()
				w.pass(time.Hour)
			}
			w.expect(https)
			if len(w.did) != 0 {
				t.Errorf("done: %v", w.did)
			}
			if w.blind && !w.problem(firewall.ProblemServices) {
				t.Error("nobody is told")
			}
			// The hours of doubt do not count as time in which nobody asked.
			w.blind, w.down, w.services = false, false, nil
			w.settle()
			w.expect(https)
		})
	}
}

func TestWhoAsks(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(s *firewall.Service)
		open    string
		refused string
	}{
		"plain":               {func(*firewall.Service) {}, https, ""},
		"annotation false":    {func(s *firewall.Service) { s.Annotation = "false" }, "no firewall", ""},
		"annotation yes":      {func(s *firewall.Service) { s.Annotation = "yes" }, "no firewall", "shop 0 annotation"},
		"being deleted":       {func(s *firewall.Service) { s.Deleting = true }, "no firewall", ""},
		"not a load balancer": {func(s *firewall.Service) { s.LoadBalancer = false }, "no firewall", "shop 0 no-load-balancer"},
		"not allowed":         {func(s *firewall.Service) { s.Ports[0].Port = 6443 }, "no firewall", "shop 6443 not-allowed"},
		"allowed for tcp only": {func(s *firewall.Service) { s.Ports[0] = firewall.ServicePort{Protocol: "UDP", Port: 8000} },
			"no firewall", "shop 8000 not-allowed"},
		"one of two allowed": {func(s *firewall.Service) {
			s.Ports = append(s.Ports, firewall.ServicePort{Protocol: "TCP", Port: 22})
		}, https, "shop 22 not-allowed"},
		"other protocol": {func(s *firewall.Service) { s.Ports[0].Protocol = "SCTP" }, "no firewall", "shop 443 protocol"},
		"two protocols and a range": {func(s *firewall.Service) {
			s.Ports = append(s.Ports, firewall.ServicePort{Protocol: "UDP", Port: 443}, firewall.ServicePort{Protocol: "TCP", Port: 8080})
		}, "tcp 443,8080 from 0.0.0.0/0; udp 443 from 0.0.0.0/0", ""},
		"both families":        {func(s *firewall.Service) { s.IPv6 = true }, "tcp 443 from 0.0.0.0/0,::/0", ""},
		"IPv6 only":            {func(s *firewall.Service) { s.IPv4, s.IPv6 = false, true }, "tcp 443 from ::/0", ""},
		"senders":              {func(s *firewall.Service) { s.Senders = []string{"10.1.2.3/8", " 198.51.100.7/32"} }, "tcp 443 from 10.0.0.0/8,198.51.100.7/32", ""},
		"IPv4 senders, both":   {func(s *firewall.Service) { s.IPv6, s.Senders = true, []string{"10.0.0.0/8"} }, "tcp 443 from 10.0.0.0/8", ""},
		"senders of no family": {func(s *firewall.Service) { s.Senders = []string{"2001:db8::/32"} }, "no firewall", "shop 0 no-address-family"},
		// A sender nobody can read must not become "everybody".
		"broken sender":       {func(s *firewall.Service) { s.Senders = []string{"office"} }, "no firewall", "shop 0 sender"},
		"one broken sender":   {func(s *firewall.Service) { s.Senders = []string{"office", "10.0.0.0/8"} }, "tcp 443 from 10.0.0.0/8", "shop 0 sender"},
		"IPv4 inside of IPv6": {func(s *firewall.Service) { s.IPv6, s.Senders = true, []string{"::ffff:0.0.0.0/96"} }, "no firewall", "shop 0 sender"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.services = []firewall.Service{service("shop", test.change)}
			w.settle()
			w.expect(test.open)
			if got := w.refusals(); got != test.refused {
				t.Errorf("refused %q, want %q", got, test.refused)
			}
		})
	}
}

func TestNothingIsAllowedByDefault(t *testing.T) {
	w := newWorld(t)
	w.in.Config.Allow = nil
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.expect("no firewall")
}

// Whatever leaves open which firewall is the controller's stops everything, in both
// directions.
func TestAmbiguousFirewall(t *testing.T) {
	mine := firewall.Description("prod")
	for name, change := range map[string]func(w *world){
		"no mark":         func(w *world) { w.firewall(ours).Description = "by hand" },
		"mark of another": func(w *world) { w.firewall(ours).Description = firewall.Description("prod-2") },
		"marks of two":    func(w *world) { w.firewall(ours).Description += firewall.Description("prod-2") },
		"another name":    func(w *world) { w.firewall(ours).Name = "Ingress" },
		"two alike": func(w *world) {
			w.firewalls = append(w.firewalls, firewall.Firewall{ID: "copy", Name: "ingress", Description: mine})
		},
		"another with the name": func(w *world) { w.firewalls = append(w.firewalls, firewall.Firewall{ID: "copy", Name: "ingress"}) },
		"another with the mark": func(w *world) {
			w.firewalls = append(w.firewalls, firewall.Firewall{ID: "copy", Name: "x", Description: mine})
		},
		"a person's has the tag": func(w *world) { w.firewall(theirs).Description = mine },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.services = []firewall.Service{service("shop")}
			w.settle()
			w.did = nil
			change(w)
			for _, services := range [][]firewall.Service{nil, {service("shop"), service("other", func(s *firewall.Service) { s.Ports[0].Port = 8000 })}} {
				w.services = services
				w.settle()
				w.pass(time.Hour)
				w.settle()
				if len(w.did) != 0 || !w.problem(firewall.ProblemAmbiguous) {
					t.Errorf("done %v, problems %v", w.did, w.last.Problems)
				}
			}
		})
	}
}

// A server goes on the controller's firewall only while another one certainly
// protects it.
func TestServerNeedsAnotherFirewall(t *testing.T) {
	for name, test := range map[string]struct {
		change func(w *world)
		state  firewall.ServerState
	}{
		"on none":              {func(w *world) { w.firewall(theirs).Servers = onIt(2, 3) }, firewall.ServerNoOtherFirewall},
		"on an inactive one":   {func(w *world) { w.firewall(theirs).Active = false }, firewall.ServerNoOtherFirewall},
		"being taken off":      {func(w *world) { w.firewall(theirs).Servers[0].Status = "deleting" }, firewall.ServerNoOtherFirewall},
		"failed there":         {func(w *world) { w.firewall(theirs).Servers[0].Status = "error_processing" }, firewall.ServerNoOtherFirewall},
		"not yet in effect":    {func(w *world) { w.firewall(theirs).Servers[0].Status = "processing" }, firewall.ServerNotOnIt},
		"a status nobody knew": {func(w *world) { w.firewall(theirs).Servers[0].Status = "" }, firewall.ServerNoOtherFirewall},
		"another address":      {func(w *world) { w.firewall(theirs).Servers[0].Addresses = []netip.Addr{address(9)} }, firewall.ServerWrong},
		"no address":           {func(w *world) { w.firewall(theirs).Servers[0].Addresses = nil }, firewall.ServerWrong},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.services = []firewall.Service{service("shop")}
			test.change(w)
			for range 5 {
				w.settle()
				w.pass(time.Hour)
			}
			if slices.Contains(w.did, "assign a") {
				t.Errorf("done: %v", w.did)
			}
			if got := w.last.Servers["a"].State; got != test.state {
				t.Errorf("the server is %s, want %s", got, test.state)
			}
		})
	}
}

// Without the other firewall the server is not taken off this one either: that
// would open every port.
func TestOtherFirewallVanishes(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.did = nil
	w.firewalls = slices.DeleteFunc(w.firewalls, func(f firewall.Firewall) bool { return f.ID == theirs })
	w.settle()
	w.pass(time.Hour)
	w.settle()
	if len(w.did) != 0 || w.last.Servers["a"].State != firewall.ServerOnlyFirewall {
		t.Errorf("done %v, server %+v", w.did, w.last.Servers["a"])
	}
	w.expect(https)
}

func TestManualChangesAreCorrected(t *testing.T) {
	accept := func(protocol, port, sender string) firewall.CloudRule {
		return firewall.CloudRule{Accept: true, Active: true, Protocol: protocol, Ports: []string{port}, Senders: []string{sender}}
	}
	for name, test := range map[string]struct {
		change func(f *firewall.Firewall)
		later  bool // only after the delay
	}{
		"rule removed":          {func(f *firewall.Firewall) { f.Rules = nil }, false},
		"rule switched off":     {func(f *firewall.Firewall) { f.Rules[0].Active = false }, false},
		"forbidden port opened": {func(f *firewall.Firewall) { f.Rules = append(f.Rules, accept("tcp", "6443", "0.0.0.0/0")) }, false},
		"everything opened":     {func(f *firewall.Firewall) { f.Rules = append(f.Rules, accept("", "443", "0.0.0.0/0")) }, false},
		"range wider than list": {func(f *firewall.Firewall) { f.Rules = append(f.Rules, accept("tcp", "443-9000", "0.0.0.0/0")) }, false},
		"rule without sender": {func(f *firewall.Firewall) {
			f.Rules = append(f.Rules, firewall.CloudRule{Accept: true, Active: true, Protocol: "tcp", Ports: []string{"443"}})
		}, false},
		"allowed port opened":     {func(f *firewall.Firewall) { f.Rules = append(f.Rules, accept("tcp", "8000", "0.0.0.0/0")) }, true},
		"server taken off":        {func(f *firewall.Firewall) { f.Servers = f.Servers[1:] }, false},
		"firewall switched off":   {func(f *firewall.Firewall) { f.Active = false }, false},
		"off, and a rule removed": {func(f *firewall.Firewall) { f.Active, f.Rules = false, nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.services = []firewall.Service{service("shop")}
			w.settle()
			w.pass(time.Hour)
			w.did = nil
			test.change(w.firewall(ours))
			w.settle()
			if test.later {
				if len(w.did) != 0 {
					t.Fatalf("too early: %v", w.did)
				}
				w.pass(5 * time.Minute)
				w.settle()
			}
			w.expect(https)
			if len(w.did) == 0 || !w.firewall(ours).Active || len(w.firewall(ours).Servers) != 3 {
				t.Errorf("done %v: %+v", w.did, w.firewall(ours))
			}
		})
	}
}

// Switching the firewall on has the effect of putting all its servers on it.
func TestInactiveFirewallOfAnUnprotectedServer(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.pass(time.Hour)
	w.did = nil
	w.firewall(ours).Active = false
	w.firewall(theirs).Servers = onIt(1, 2)
	w.settle()
	if len(w.did) != 0 || !w.problem(firewall.ProblemInactive) {
		t.Errorf("done %v, problems %v", w.did, w.last.Problems)
	}
}

// Contabo writes the same rules in other words and another order.
func TestSameRulesInOtherWords(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop", func(s *firewall.Service) {
		s.IPv6 = true
		s.Ports = append(s.Ports, firewall.ServicePort{Protocol: "TCP", Port: 8000})
	})}
	w.settle()
	w.pass(time.Hour)
	w.did = nil
	drop := firewall.CloudRule{Active: true}
	w.firewall(ours).Rules = []firewall.CloudRule{drop,
		{Accept: true, Active: true, Protocol: "tcp", Ports: []string{"8000", "443-443"}, Senders: []string{"::/0"}},
		{Accept: true, Active: true, Protocol: "tcp", Ports: []string{"443", "8000"}, Senders: []string{"AnyIPv4"}},
	}
	w.settle()
	if len(w.did) != 0 {
		t.Errorf("done: %v", w.did)
	}
}

// Contabo accepts the rules and goes on showing others.
func TestWritesAreNotRepeatedWithoutEnd(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.services = append(w.services, service("more", func(s *firewall.Service) { s.Ports[0].Port = 8000 }))
	w.did = nil
	for range 360 {
		before := w.firewall(ours).Rules
		w.step()
		w.firewall(ours).Rules = before
		w.pass(10 * time.Second)
	}
	if n := len(w.did); n < 10 || n > 13 {
		t.Errorf("%d writes in an hour", n)
	}
	if !w.problem(firewall.ProblemRulesDiffer) {
		t.Error("nobody is told")
	}
}

func TestVanishedFirewallIsNotDoubled(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.pass(time.Hour)
	w.did = nil
	all := w.firewalls
	w.firewalls = all[:1]
	w.settle()
	if len(w.did) != 0 || w.last.Again > 30*time.Second {
		t.Fatalf("one answer without it: done %v, again in %s", w.did, w.last.Again)
	}
	w.firewalls = all
	w.settle()
	w.firewalls = slices.Clone(all[:1])
	w.settle()
	w.pass(30 * time.Second)
	w.settle()
	w.expect(https)
	if w.did[0] != "create" {
		t.Errorf("done: %v", w.did)
	}
}

func TestCreateOfUnknownResult(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	d := w.decide()
	if d.Next == nil || d.Next.Action != firewall.ActionCreate {
		t.Fatalf("got %+v", d)
	}
	w.in.Memory.Took(*d.Next, false, w.in.Now)
	w.pass(20 * time.Second)
	if d := w.decide(); d.Next != nil {
		t.Errorf("again after 20 seconds: %s", d.Next.Text)
	}
	w.pass(20 * time.Second)
	if d := w.decide(); d.Next == nil {
		t.Error("never again")
	}
}

func TestDryRunSaysEverything(t *testing.T) {
	w := newWorld(t)
	w.in.Config.Enforce = false
	w.services = []firewall.Service{service("shop")}
	w.settle()
	w.expect("no firewall")
	var actions []string
	for _, s := range w.last.Would {
		actions = append(actions, strings.TrimSpace(string(s.Action)+" "+s.Node))
	}
	if got := strings.Join(actions, ", "); got != "create, assign a, assign b, assign c" || w.last.Left != 4 {
		t.Errorf("would: %s", got)
	}
}

func TestPortsPerRule(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("many", func(s *firewall.Service) {
		s.Ports = nil
		for port := range int32(40) {
			s.Ports = append(s.Ports, firewall.ServicePort{Protocol: "TCP", Port: 8000 + port})
		}
	}), service("office", func(s *firewall.Service) { s.Senders = []string{"10.0.0.0/8"} })}
	w.settle()
	var sizes []int
	for _, r := range w.firewall(ours).Rules {
		if r.Accept {
			sizes = append(sizes, len(r.Ports))
		}
	}
	if fmt.Sprint(sizes) != "[1 15 15 10]" {
		t.Errorf("ports per rule: %v", sizes)
	}
	w.did = nil
	w.pass(time.Hour)
	w.settle()
	if len(w.did) != 0 {
		t.Errorf("read back, the same rules look different: %v", w.did)
	}
}

func TestUnknownServerIsReported(t *testing.T) {
	w := newWorld(t)
	w.services = []firewall.Service{service("shop")}
	w.settle()
	delete(w.in.Config.Servers, "c")
	w.did = nil
	w.settle()
	if !w.problem(firewall.ProblemUnknownServer) || len(w.did) != 0 {
		t.Errorf("done %v, problems %v", w.did, w.last.Problems)
	}
}

func TestParsePorts(t *testing.T) {
	for _, wrong := range []string{"", "0", "65536", "90-80", "80-", "-80", "http", "80,81", "0-10", "+80"} {
		if p, err := firewall.ParsePorts("tcp", wrong); err == nil {
			t.Errorf("%q is read as %s", wrong, p)
		}
	}
}

// Random changes by people, Kubernetes and Contabo. The rules that keep a cluster
// safe have to hold after every single step.
func TestNeverUnsafeUnderRandomChanges(t *testing.T) {
	for seed := range uint64(400) {
		r := rand.New(rand.NewPCG(seed, 1))
		w := newWorld(t)
		asked := map[string]time.Time{} // when an opening was last asked for, as the controller could see
		statuses := []string{"ok", "ok", "ok", "processing", "deleting", "error_processing", ""}
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d: %s; done %v", seed, fmt.Sprintf(format, args...), w.did)
		}
		for range 300 {
			switch r.IntN(12) {
			case 0:
				w.services = nil
			case 1:
				w.services = []firewall.Service{service("shop", func(s *firewall.Service) {
					s.Ports[0].Port = []int32{443, 8000, 8001, 6443, 22}[r.IntN(5)]
				})}
			case 2:
				w.blind = !w.blind
			case 3:
				w.down = !w.down
			case 4:
				s := w.firewall(theirs).Servers
				if len(s) > 0 {
					s[r.IntN(len(s))].Status = statuses[r.IntN(len(statuses))]
				}
			case 5:
				w.firewall(theirs).Servers = onIt([]int64{1, 2, 3}[r.IntN(3):]...)
			case 6:
				w.firewall(theirs).Active = r.IntN(3) > 0
			case 7:
				if f := w.firewall(ours); f != nil {
					f.Rules = stored(nil)
				}
			case 8:
				if f := w.firewall(ours); f != nil {
					f.Description = []string{"", firewall.Description("prod"), firewall.Description("prod")}[r.IntN(3)]
				}
			case 9:
				w.in.Memory = firewall.Memory{} // another copy leads
			case 10:
				if f := w.firewall(ours); f != nil {
					f.Active = false
				}
			}
			w.pass(time.Duration(r.IntN(120)) * time.Second)

			before := map[string]bool{}
			if f := w.firewall(ours); f != nil {
				for _, rule := range f.Rules {
					if rule.Accept {
						for _, port := range rule.Ports {
							before[port] = true
						}
					}
				}
			}
			known := !w.blind && !w.down
			if known {
				for _, s := range w.services {
					asked[fmt.Sprint(s.Ports[0].Port)] = w.in.Now
				}
			}
			d := w.decide()
			if d.Next == nil {
				continue
			}
			s := *d.Next
			f := w.firewall(ours)
			switch {
			case !known:
				fail("%s in doubt", s.Text)
			case f != nil && !strings.Contains(f.Description, "cluster=prod]"):
				fail("%s on a firewall without the mark", s.Text)
			case s.FirewallID == theirs || s.FirewallID == "" && s.Action != firewall.ActionCreate:
				fail("%s on somebody else's firewall", s.Text)
			}
			protected := func(id int64) bool {
				other := w.firewall(theirs)
				return other.Active && slices.ContainsFunc(other.Servers, func(s firewall.OnFirewall) bool { return s.InstanceID == id && s.Status == "ok" })
			}
			if s.Action == firewall.ActionAssign && !protected(w.in.Config.Servers[s.Node].InstanceID) {
				fail("%s, which nothing else protects", s.Text)
			}
			if s.Action == firewall.ActionActivate {
				for _, server := range f.Servers {
					if !protected(server.InstanceID) {
						fail("%s, although nothing else protects %d", s.Text, server.InstanceID)
					}
				}
			}
			after := map[string]bool{}
			for _, rule := range s.Rules {
				for _, port := range rule.Ports {
					after[port] = true
					if port == "6443" || port == "22" {
						fail("%s opens a forbidden port", s.Text)
					}
				}
			}
			if s.Action == firewall.ActionWriteRules {
				for port := range before {
					if !after[port] && w.in.Now.Sub(asked[port]) < 5*time.Minute {
						fail("%s closes %s, asked for %s ago", s.Text, port, w.in.Now.Sub(asked[port]))
					}
				}
			}
			switch s.Action {
			case firewall.ActionCreate:
				w.firewalls = append(w.firewalls, firewall.Firewall{ID: ours, Name: "ingress", Description: firewall.Description("prod"), Active: true, Rules: stored(s.Rules)})
			case firewall.ActionWriteRules:
				f.Rules = stored(s.Rules)
			case firewall.ActionActivate:
				f.Active = true
			case firewall.ActionAssign:
				f.Servers = append(f.Servers, onIt(w.in.Config.Servers[s.Node].InstanceID)...)
			}
			w.did = append(w.did, string(s.Action))
			w.in.Memory.Took(s, r.IntN(4) > 0, w.in.Now)
		}
	}
}
