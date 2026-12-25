package firewall

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Ports is a port or a range of ports of one protocol.
type Ports struct {
	Protocol    string // "tcp" or "udp"
	First, Last uint16
}

// ParsePorts reads "443" or "30000-32767".
func ParsePorts(protocol, text string) (Ports, error) {
	if protocol != "tcp" && protocol != "udp" {
		return Ports{}, fmt.Errorf("the protocol %q is neither tcp nor udp", protocol)
	}
	from, to, isRange := strings.Cut(strings.TrimSpace(text), "-")
	if !isRange {
		to = from
	}
	first, err := strconv.ParseUint(strings.TrimSpace(from), 10, 16)
	last, err2 := strconv.ParseUint(strings.TrimSpace(to), 10, 16)
	if err != nil || err2 != nil || first == 0 || first > last {
		return Ports{}, fmt.Errorf("%q is neither a port nor a range such as 30000-32767", text)
	}
	return Ports{protocol, uint16(first), uint16(last)}, nil
}

func (p Ports) numbers() string {
	if p.First == p.Last {
		return strconv.Itoa(int(p.First))
	}
	return fmt.Sprintf("%d-%d", p.First, p.Last)
}

func (p Ports) String() string { return p.Protocol + " " + p.numbers() }

func (p Ports) covers(other Ports) bool {
	return p.Protocol == other.Protocol && p.First <= other.First && other.Last <= p.Last
}

// Opening is the smallest thing that is opened and closed: ports for one range of
// senders. Rules are compared as sets of these, because Contabo may answer with
// the same rules in another order.
type Opening struct {
	Ports
	From netip.Prefix
}

func (o Opening) String() string { return o.Ports.String() + " from " + o.From.String() }

func compareOpenings(a, b Opening) int {
	return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.First, b.First), cmp.Compare(a.Last, b.Last),
		a.From.Addr().Compare(b.From.Addr()), cmp.Compare(a.From.Bits(), b.From.Bits()))
}

func sorted(set map[Opening]bool) []Opening {
	all := make([]Opening, 0, len(set))
	for o := range set {
		all = append(all, o)
	}
	slices.SortFunc(all, compareOpenings)
	return all
}

// List writes openings for a person.
func List(openings []Opening) string {
	texts := make([]string, len(openings))
	for i, o := range openings {
		texts[i] = o.String()
	}
	return strings.Join(texts, ", ")
}

// Rule is a rule as it is sent to Contabo: every port for every sender.
type Rule struct {
	Protocol string
	Ports    []string
	Senders  []netip.Prefix
}

// Contabo's description allows this many entries of ports in a rule.
const portsPerRule = 15

// rules puts openings with the same senders into one rule.
func rules(openings []Opening) []Rule {
	senders := map[Ports][]netip.Prefix{}
	var order []Ports
	for _, o := range openings {
		if _, before := senders[o.Ports]; !before {
			order = append(order, o.Ports)
		}
		senders[o.Ports] = append(senders[o.Ports], o.From)
	}
	all := []Rule{}
	at := map[string]int{}
	for _, p := range order {
		key := p.Protocol + fmt.Sprint(senders[p])
		i, there := at[key]
		if !there || len(all[i].Ports) == portsPerRule {
			i = len(all)
			at[key] = i
			all = append(all, Rule{Protocol: p.Protocol, Senders: senders[p]})
		}
		all[i].Ports = append(all[i].Ports, p.numbers())
	}
	return all
}

// CloudRule is a rule as Contabo answers it.
type CloudRule struct {
	Accept, Active bool
	Protocol       string
	Ports, Senders []string
}

// openings reads the rules of a firewall. Rules this controller would never write
// are only described, in foreign.
func openings(rules []CloudRule) (open map[Opening]bool, foreign []string) {
	open = map[Opening]bool{}
	for _, r := range rules {
		// Contabo ends every firewall with a rule of its own that drops the rest.
		// It takes no such rule from others.
		if !r.Accept {
			continue
		}
		found, ok := r.openings()
		if !ok || !r.Active {
			foreign = append(foreign, fmt.Sprintf("protocol %q, ports %q, senders %q, active %t", r.Protocol, r.Ports, r.Senders, r.Active))
			continue
		}
		for _, o := range found {
			open[o] = true
		}
	}
	return open, foreign
}

func (r CloudRule) openings() ([]Opening, bool) {
	var all []Opening
	for _, text := range r.Ports {
		ports, err := ParsePorts(r.Protocol, text)
		if err != nil {
			return nil, false
		}
		for _, sender := range r.Senders {
			from, ok := parseSender(sender)
			if !ok {
				return nil, false
			}
			all = append(all, Opening{ports, from})
		}
	}
	return all, len(all) > 0
}

var (
	everyIPv4 = netip.MustParsePrefix("0.0.0.0/0")
	everyIPv6 = netip.MustParsePrefix("::/0")
)

// parseSender brings a range into the one form that can be compared.
func parseSender(text string) (netip.Prefix, bool) {
	text = strings.TrimSpace(text)
	switch text {
	case "AnyIPv4":
		return everyIPv4, true
	case "AnyIPv6":
		return everyIPv6, true
	}
	if address, err := netip.ParseAddr(text); err == nil && address.Zone() == "" && !address.Is4In6() {
		return netip.PrefixFrom(address, address.BitLen()), true
	}
	prefix, err := netip.ParsePrefix(text)
	if err != nil || prefix.Addr().Is4In6() {
		return netip.Prefix{}, false
	}
	return prefix.Masked(), true
}
