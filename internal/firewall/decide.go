// Package firewall decides which ports Contabo's firewall opens for the Services
// of a cluster. It calls nobody, knows neither Kubernetes nor Contabo's API, and
// gets the time as a value.
//
// Two facts about Contabo shape the rules. A server on no firewall is open on every
// port, and once it is on one, everything no rule accepts is dropped. So putting a
// server on its first firewall closes all other ports, and taking it off its last
// one opens all of them. A server can be on several firewalls, whose rules add up.
package firewall

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// Annotation on a Service asks for its ports to be opened, with the value "true".
const Annotation = fence.AnnotationPrefix + "open-firewall"

const (
	DefaultCloseDelay   = 5 * time.Minute
	DefaultCompareEvery = 5 * time.Minute

	// Until the next look after a change, and for how long changes are followed.
	soon      = 5 * time.Second
	following = time.Minute
	// A list right after a change could still be the old one.
	settling = 30 * time.Second
)

type Config struct {
	Enforce bool   // false is a dry run
	Name    string // of the controller's own firewall
	Cluster string // told apart by the mark in the firewall's description
	Allow   []Ports
	Servers map[string]fence.Server

	CloseDelay   time.Duration // from the last Service that asked until a port closes
	CompareEvery time.Duration
}

// Service is one that has the annotation.
type Service struct {
	Namespace, Name, UID string
	Annotation           string
	LoadBalancer         bool
	Deleting             bool
	Ports                []ServicePort
	Senders              []string // empty means everybody
	IPv4, IPv6           bool     // the Service's families of addresses
}

type ServicePort struct {
	Protocol string // as Kubernetes writes it, such as "TCP"
	Port     int32
}

// Firewall is one of the account's. Of those that are not the controller's own only
// the servers on it count.
type Firewall struct {
	ID, Name, Description string
	Active                bool
	Rules                 []CloudRule
	Servers               []OnFirewall
}

// OnFirewall is a server Contabo lists on a firewall. Status is "ok" once the rules
// are in effect there.
type OnFirewall struct {
	InstanceID int64
	Addresses  []netip.Addr
	Status     string
	Error      string
}

type Input struct {
	Now    time.Time
	Config Config
	// The flags are false when the list could not be read: an empty list and no
	// list are different things.
	Services       []Service
	ServicesKnown  bool
	Firewalls      []Firewall
	FirewallsKnown bool
	Memory         Memory
}

// Memory is what the leading copy remembers between two decisions. Losing it is
// harmless: what is open stands in Contabo's firewall, and the wait before a port
// closes begins anew, so it closes later and never sooner.
type Memory struct {
	Unasked map[Opening]time.Time // since when no Service asks for what is open

	seen      bool      // the controller's own firewall was there
	missing   time.Time // since when it is not
	created   time.Time
	activated time.Time
	wrote     time.Time
	written   string
	assigned  map[string]time.Time
	changed   time.Time
}

// Took notes a step that was tried. A create or an assignment that failed may still
// have worked, so the next look has to show it before it is tried again.
func (m *Memory) Took(s Step, worked bool, now time.Time) {
	m.changed = now
	switch s.Action {
	case ActionCreate:
		m.created = now
	case ActionActivate:
		m.activated = now
	case ActionAssign:
		if m.assigned == nil {
			m.assigned = map[string]time.Time{}
		}
		m.assigned[s.Node] = now
	case ActionWriteRules:
		if worked {
			m.wrote, m.written = now, fmt.Sprint(s.Rules)
		}
	}
}

type Action string

const (
	ActionCreate     Action = "create"
	ActionWriteRules Action = "write-rules"
	ActionActivate   Action = "activate"
	ActionAssign     Action = "assign"
)

// Step is one change at Contabo. There is none that takes a server off a firewall
// or deletes a firewall.
type Step struct {
	Action     Action
	FirewallID string
	Rules      []Rule
	Opens      []Opening
	Closes     []Opening
	Node       string
	Text       string
}

type ProblemKind string

const (
	ProblemLogin         ProblemKind = "login"          // missing, turned down, or without the right
	ProblemContabo       ProblemKind = "contabo"        // no usable answer
	ProblemServices      ProblemKind = "services"       // Kubernetes does not list them
	ProblemAmbiguous     ProblemKind = "ambiguous"      // no firewall is the controller's own for certain
	ProblemInactive      ProblemKind = "inactive"       // switched off, and unsafe to switch on
	ProblemRulesDiffer   ProblemKind = "rules-differ"   // Contabo took the rules and shows others
	ProblemUnknownServer ProblemKind = "unknown-server" // on the firewall, but not in the configuration
)

type Problem struct {
	Kind ProblemKind
	Text string
}

// ServerState is how a configured server stands to the controller's firewall.
type ServerState string

const (
	ServerInEffect        ServerState = "in-effect"
	ServerPending         ServerState = "pending"           // Contabo is still putting the rules on it
	ServerFailed          ServerState = "failed"            // Contabo reports an error for it
	ServerNotOnIt         ServerState = "not-on-it"         // to be put on it, when a Service asks
	ServerNoOtherFirewall ServerState = "no-other-firewall" // left alone: it would lose every other port
	ServerOnlyFirewall    ServerState = "only-firewall"     // it is on no other one, so its other ports are closed
	ServerWrong           ServerState = "wrong-server"      // the id belongs to another address
)

var ServerStates = []ServerState{ServerInEffect, ServerPending, ServerFailed, ServerNotOnIt, ServerNoOtherFirewall, ServerOnlyFirewall, ServerWrong}

type Server struct {
	State ServerState
	Text  string
}

// Refusal is a port, or a whole Service, that is not opened although it asks.
type Refusal struct {
	Service  Service
	Port     int32 // 0 for the whole Service
	Protocol string
	Reason   string
	Text     string
}

const (
	RefusedNotAllowed      = "not-allowed"
	RefusedProtocol        = "protocol"
	RefusedSender          = "sender"
	RefusedAnnotation      = "annotation"
	RefusedNoLoadBalancer  = "no-load-balancer"
	RefusedNoAddressFamily = "no-address-family"
)

// Asking is a Service with what it may have.
type Asking struct {
	Service  Service
	Openings []Opening
}

type Decision struct {
	Next  *Step  // to be done now, before asking again
	Would []Step // in a dry run: everything that would be done
	Left  int    // steps until the firewall is as it should be

	Asking   []Asking
	Refused  []Refusal
	Problems []Problem
	Servers  map[string]Server // empty while nothing is known about them

	Open, Closing int // openings in the firewall, and those of them that nobody asks for
	Again         time.Duration
	Memory        Memory
}

// Decide says what to do next. Whenever something is not known for certain, the
// answer is to change nothing.
func Decide(in Input) Decision {
	d := Decision{Memory: in.Memory, Again: in.Config.CompareEvery, Servers: map[string]Server{}}
	if !in.ServicesKnown {
		d.Problems = append(d.Problems, Problem{ProblemServices, "Kubernetes' list of Services is not known, so every rule stays as it is"})
		return d
	}
	wanted := map[Opening]bool{}
	d.Asking, d.Refused = asked(in.Services, in.Config.Allow)
	for _, a := range d.Asking {
		for _, o := range a.Openings {
			wanted[o] = true
		}
	}
	if !in.FirewallsKnown {
		return d
	}

	own, others, unclear := find(in.Firewalls, in.Config)
	if unclear != "" {
		d.Problems = append(d.Problems, Problem{ProblemAmbiguous, unclear})
		return d
	}
	steps := d.plan(in, own, others, wanted)
	d.Left = len(steps)
	if !in.Config.Enforce {
		d.Would = steps
	} else if len(steps) > 0 {
		d.Next = &steps[0]
	}
	if in.Now.Sub(d.Memory.changed) < following {
		d.Again = min(d.Again, soon)
	}
	return d
}

func (d *Decision) plan(in Input, own *Firewall, others []Firewall, wanted map[Opening]bool) []Step {
	target, steps := wanted, []Step(nil)
	ready := map[string]bool{}
	for node, server := range in.Config.Servers {
		d.Servers[node], ready[node] = stand(server, own, others)
	}

	if own == nil {
		if d.Memory.missing.IsZero() {
			d.Memory.missing = in.Now
		}
		// One answer that leaves it out could be a mistake, and a second firewall of
		// the same name would stop everything.
		if d.Memory.seen && in.Now.Sub(d.Memory.missing) < settling {
			d.Again = min(d.Again, settling)
			return nil
		}
		d.Memory.Unasked = nil
		able := slices.ContainsFunc(nodes(in.Config), func(node string) bool { return ready[node] })
		// Without a server to put on it, a new firewall would be of no use.
		if len(wanted) == 0 || !able || in.Now.Sub(d.Memory.created) < settling {
			return nil
		}
		opens := sorted(wanted)
		steps = append(steps, Step{Action: ActionCreate, Rules: rules(opens), Opens: opens,
			Text: fmt.Sprintf("create the firewall %q that accepts %s", in.Config.Name, List(opens))})
	} else {
		d.Memory.seen, d.Memory.missing = true, time.Time{}
		var write *Step
		target, write = d.compare(in, own, wanted)
		if write != nil {
			steps = append(steps, *write)
		}
		if !own.Active && len(target) > 0 {
			switch alone := onlyHere(own, others); {
			case len(alone) > 0:
				d.Problems = append(d.Problems, Problem{ProblemInactive, fmt.Sprintf(
					"somebody has switched the firewall %q off, and it stays off: the servers %v are on no other active firewall and would lose every other port", own.Name, alone)})
				return steps
			case in.Now.Sub(d.Memory.activated) < in.Config.CompareEvery:
				return steps
			}
			steps = append(steps, Step{Action: ActionActivate, FirewallID: own.ID, Text: fmt.Sprintf("switch the firewall %q on again", own.Name)})
		}
		for _, s := range own.Servers {
			if !slices.ContainsFunc(nodes(in.Config), func(node string) bool { return in.Config.Servers[node].InstanceID == s.InstanceID }) {
				d.Problems = append(d.Problems, Problem{ProblemUnknownServer, fmt.Sprintf(
					"server %d is on the firewall %q and is not in the list of nodes; the ports are open there too", s.InstanceID, own.Name)})
			}
		}
	}

	if len(target) == 0 {
		return steps
	}
	for _, node := range nodes(in.Config) {
		if !ready[node] || in.Now.Sub(d.Memory.assigned[node]) < in.Config.CompareEvery {
			continue
		}
		step := Step{Action: ActionAssign, Node: node, Text: fmt.Sprintf("put server %d of node %s on the firewall %q", in.Config.Servers[node].InstanceID, node, in.Config.Name)}
		if own != nil {
			step.FirewallID = own.ID
		}
		steps = append(steps, step)
	}
	return steps
}

// compare returns what the firewall is to accept, and the step that is needed when
// it accepts something else.
func (d *Decision) compare(in Input, own *Firewall, wanted map[Opening]bool) (map[Opening]bool, *Step) {
	open, foreign := openings(own.Rules)
	target := map[Opening]bool{}
	for o := range wanted {
		target[o] = true
	}
	unasked := map[Opening]time.Time{}
	for o := range open {
		// The wait is for a Service that is created again. What the configuration
		// forbids could not be opened by one, so it closes at once.
		if wanted[o] || !allowed(in.Config.Allow, o.Ports) {
			continue
		}
		since, before := d.Memory.Unasked[o]
		if !before {
			since = in.Now
		}
		unasked[o] = since
		if left := since.Add(in.Config.CloseDelay).Sub(in.Now); left > 0 {
			target[o] = true
			d.Closing++
			d.Again = min(d.Again, left)
		}
	}
	d.Memory.Unasked, d.Open = unasked, len(open)

	var opens, closes []Opening
	for _, o := range sorted(target) {
		if !open[o] {
			opens = append(opens, o)
		}
	}
	for _, o := range sorted(open) {
		if !target[o] {
			closes = append(closes, o)
		}
	}
	if len(opens)+len(closes)+len(foreign) == 0 {
		return target, nil
	}
	step := &Step{Action: ActionWriteRules, FirewallID: own.ID, Rules: rules(sorted(target)), Opens: opens, Closes: closes}
	var parts []string
	if len(opens) > 0 {
		parts = append(parts, "open "+List(opens))
	}
	if len(closes) > 0 {
		parts = append(parts, "close "+List(closes))
	}
	if len(foreign) > 0 {
		parts = append(parts, "remove rules this controller does not write: "+strings.Join(foreign, "; "))
	}
	step.Text = fmt.Sprintf("in the firewall %q: %s", own.Name, strings.Join(parts, "; "))

	// The same rules again would get the same answer again, so this must not
	// become a loop of writes.
	if since := in.Now.Sub(d.Memory.wrote); d.Memory.written == fmt.Sprint(step.Rules) && since < in.Config.CompareEvery {
		if since >= settling {
			d.Problems = append(d.Problems, Problem{ProblemRulesDiffer, "Contabo accepted the rules and shows others; still to do " + step.Text})
		}
		return target, nil
	}
	return target, step
}

func nodes(c Config) []string {
	names := make([]string, 0, len(c.Servers))
	for name := range c.Servers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

const markStart = "[contabo-ccm cluster="

func mark(cluster string) string { return markStart + cluster + "]" }

// Description is what the controller's firewall is recognised by, besides its name.
func Description(cluster string) string {
	return "Managed by contabo-cloud-controller-manager. Do not edit: changes are undone. " + mark(cluster)
}

// find returns the controller's own firewall, or nil when there is none. When a
// firewall has only the name or only the mark, or two have them, somebody has
// changed or copied it, and unclear says so.
func find(all []Firewall, c Config) (own *Firewall, others []Firewall, unclear string) {
	var found []string
	for i, f := range all {
		named := f.Name == c.Name
		marked := strings.Contains(f.Description, mark(c.Cluster))
		if !named && !marked {
			others = append(others, f)
			continue
		}
		what := "has the name and the mark"
		switch {
		case !marked:
			what = "has the name but not the mark " + mark(c.Cluster) + " in its description"
		case !named:
			what = fmt.Sprintf("has the mark but the name %q", f.Name)
		case strings.Count(f.Description, markStart) > 1:
			what = "has the marks of several clusters"
		default:
			own = &all[i]
		}
		found = append(found, fmt.Sprintf("%s %s", f.ID, what))
	}
	if len(found) > 1 || len(found) == 1 && own == nil {
		return nil, nil, fmt.Sprintf("nothing is changed, because it is not certain which firewall belongs to this controller (name %q): %s", c.Name, strings.Join(found, "; "))
	}
	return own, others, ""
}

func on(f *Firewall, id int64) *OnFirewall {
	if f == nil {
		return nil
	}
	for i := range f.Servers {
		if f.Servers[i].InstanceID == id {
			return &f.Servers[i]
		}
	}
	return nil
}

// elsewhere is whether another active firewall holds a server. Sure means that its
// rules are in effect there; a server Contabo is taking off counts for nothing.
func elsewhere(id int64, others []Firewall) (where *OnFirewall, sure bool) {
	for i := range others {
		s := on(&others[i], id)
		if s == nil || !others[i].Active {
			continue
		}
		switch s.Status {
		case "ok":
			return s, true
		case "processing":
			where = s
		}
	}
	return where, false
}

func onlyHere(own *Firewall, others []Firewall) (alone []int64) {
	for _, s := range own.Servers {
		if _, sure := elsewhere(s.InstanceID, others); !sure {
			alone = append(alone, s.InstanceID)
		}
	}
	return alone
}

// stand also says whether the server may be put on the controller's firewall.
func stand(server fence.Server, own *Firewall, others []Firewall) (s Server, ready bool) {
	other, sure := elsewhere(server.InstanceID, others)
	here := on(own, server.InstanceID)
	for _, one := range []*OnFirewall{here, other} {
		if one != nil && !slices.ContainsFunc(one.Addresses, func(a netip.Addr) bool { return a.Unmap() == server.Address.Unmap() }) {
			return Server{ServerWrong, fmt.Sprintf("Contabo's server %d has the addresses %v, not %s", server.InstanceID, one.Addresses, server.Address)}, false
		}
	}
	switch {
	case here == nil && other == nil:
		return Server{ServerNoOtherFirewall, fmt.Sprintf("server %d is on no other firewall that is active and in effect there, so it is probably open on every port; "+
			"on the controller's firewall alone it would lose every port no Service asks for, so it is left alone", server.InstanceID)}, false
	case here == nil:
		return Server{State: ServerNotOnIt}, sure
	case other == nil:
		return Server{ServerOnlyFirewall, fmt.Sprintf("server %d is on the controller's firewall and on no other active one, so all ports are closed there that no Service asks for", server.InstanceID)}, false
	case here.Status == "ok":
		return Server{State: ServerInEffect}, false
	case here.Status == "processing":
		return Server{State: ServerPending}, false
	}
	return Server{ServerFailed, fmt.Sprintf("Contabo reports %q for server %d on the controller's firewall: %s", here.Status, server.InstanceID, here.Error)}, false
}

func allowed(allow []Ports, p Ports) bool {
	return slices.ContainsFunc(allow, func(a Ports) bool { return a.covers(p) })
}

// asked translates the Services into what may be opened for them and what not.
func asked(services []Service, allow []Ports) (asking []Asking, refused []Refusal) {
	for _, s := range services {
		if s.Deleting || s.Annotation == "" || s.Annotation == "false" {
			continue
		}
		refuse := func(port ServicePort, reason, format string, args ...any) {
			refused = append(refused, Refusal{s, port.Port, port.Protocol, reason, fmt.Sprintf(format, args...)})
		}
		if s.Annotation != "true" {
			refuse(ServicePort{}, RefusedAnnotation, "nothing is opened: the annotation %s is %q and has to be \"true\"", Annotation, s.Annotation)
			continue
		}
		if !s.LoadBalancer {
			refuse(ServicePort{}, RefusedNoLoadBalancer, "nothing is opened: the Service is not of the type LoadBalancer")
			continue
		}
		from, wrong := senders(s)
		if len(wrong) > 0 {
			refuse(ServicePort{}, RefusedSender, "these senders are not address ranges and are left out: %q", wrong)
		}
		if len(from) == 0 {
			if len(wrong) == 0 {
				refuse(ServicePort{}, RefusedNoAddressFamily, "nothing is opened: none of the allowed senders is of an address family the Service has")
			}
			continue
		}
		set := map[Opening]bool{}
		for _, p := range s.Ports {
			ports, err := ParsePorts(strings.ToLower(p.Protocol), fmt.Sprint(p.Port))
			switch {
			case err != nil:
				refuse(p, RefusedProtocol, "%s %d is not opened: %v", p.Protocol, p.Port, err)
			case !allowed(allow, ports):
				refuse(p, RefusedNotAllowed, "%s is not opened: the controller's configuration does not allow it (firewall.allow)", ports)
			default:
				for _, prefix := range from {
					set[Opening{ports, prefix}] = true
				}
			}
		}
		if len(set) > 0 {
			asking = append(asking, Asking{s, sorted(set)})
		}
	}
	return asking, refused
}

// senders returns the ranges of the families the Service has. One that cannot be
// read must not turn into "everybody", so an empty result opens nothing.
func senders(s Service) (from []netip.Prefix, wrong []string) {
	texts := s.Senders
	if len(texts) == 0 {
		texts = []string{everyIPv4.String(), everyIPv6.String()}
	}
	for _, text := range texts {
		prefix, ok := parseSender(text)
		switch {
		case !ok:
			wrong = append(wrong, text)
		case prefix.Addr().Is4() && s.IPv4, prefix.Addr().Is6() && s.IPv6:
			from = append(from, prefix)
		}
	}
	return from, wrong
}
