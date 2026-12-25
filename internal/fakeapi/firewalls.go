package fakeapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
)

// processing is how long Contabo took to put rules on a server on a real account.
const processing = 3 * time.Second

// The API user FirewallUser may do the operations below and nothing else, and
// APIUser may do everything else.
const (
	FirewallUser     = "firewall@example.com"
	FirewallPassword = "fake-firewall-password"

	firewallToken = "fake-firewall-token"
)

var firewallOperations = []string{"retrieveFirewallList", "createFirewall", "putFirewall", "patchFirewall", "assignInstanceFirewall"}

// A firewall list is a slice, because the order in which it answers changes.
type firewallEntry struct {
	contabo.FirewallResponse
	servers map[int64]*onFirewall
}

type onFirewall struct {
	since time.Time // when Contabo began to put the rules on the server
	stuck contabo.InstanceStatusRepresentationStatus
}

// Rule is a rule that accepts one protocol, as a person would make it in the panel.
func Rule(protocol string, ports []string, senders ...string) contabo.FirewallRuleRequest {
	ipv4, ipv6 := []string{}, []string{}
	for _, sender := range senders {
		if strings.Contains(sender, ":") {
			ipv6 = append(ipv6, sender)
		} else {
			ipv4 = append(ipv4, sender)
		}
	}
	return contabo.FirewallRuleRequest{
		Protocol: contabo.FirewallRuleRequestProtocol(protocol), DestPorts: ports, SrcCidr: contabo.SrcCidr{Ipv4: &ipv4, Ipv6: &ipv6},
		Action: contabo.FirewallRuleRequestActionAccept, Status: contabo.FirewallRuleRequestStatusActive,
	}
}

// AddFirewall puts an active firewall in place, with servers whose rules are in
// effect, and returns its id.
func (s *Server) AddFirewall(name, description string, rules []contabo.FirewallRuleRequest, servers ...int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.addFirewall(name, description, contabo.FirewallResponseStatusActive, rules)
	for _, id := range servers {
		f.servers[id] = &onFirewall{}
	}
	return f.FirewallId
}

// ChangeFirewall alters what the stand-in answers about a firewall, also in ways
// that make no sense.
func (s *Server) ChangeFirewall(id string, change func(*contabo.FirewallResponse)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.firewall(id).FirewallResponse)
}

// SetFirewallRules is a change of the rules by a person.
func (s *Server) SetFirewallRules(id string, rules ...contabo.FirewallRuleRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setRules(s.firewall(id), rules)
}

// TakeOff takes a server off a firewall, as a person can.
func (s *Server) TakeOff(id string, server int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.firewall(id).servers, server)
}

// Stick leaves a server on a firewall in one status, until it is empty again.
func (s *Server) Stick(id string, server int64, status contabo.InstanceStatusRepresentationStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.firewall(id).servers[server].stuck = status
}

func (s *Server) RemoveFirewall(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.firewalls = slices.DeleteFunc(s.firewalls, func(f *firewallEntry) bool { return f.FirewallId == id })
}

// Firewalls returns all firewalls as they are now, in the order they were made.
func (s *Server) Firewalls() []contabo.FirewallResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := []contabo.FirewallResponse{}
	for _, f := range s.firewalls {
		all = append(all, s.firewallAnswer(f))
	}
	return all
}

func (s *Server) firewall(id string) *firewallEntry {
	for _, f := range s.firewalls {
		if f.FirewallId == id {
			return f
		}
	}
	return nil
}

func (s *Server) addFirewall(name, description string, status contabo.FirewallResponseStatus, rules []contabo.FirewallRuleRequest) *firewallEntry {
	s.lastFirewall++
	now := s.now().UTC()
	f := &firewallEntry{servers: map[int64]*onFirewall{}, FirewallResponse: contabo.FirewallResponse{
		FirewallId: fmt.Sprintf("b943b25a-c8b5-4570-9135-%012d", s.lastFirewall), Name: name, Description: description, Status: status,
		CreatedDate: now, UpdatedDate: now, TenantId: tenantID, CustomerId: customerID,
	}}
	s.setRules(f, rules)
	s.firewalls = append(s.firewalls, f)
	return f
}

// setRules replaces all rules and has them put on the servers anew.
func (s *Server) setRules(f *firewallEntry, rules []contabo.FirewallRuleRequest) {
	f.Rules.Inbound = []contabo.FirewallRuleResponse{}
	for _, rule := range rules {
		stored := contabo.FirewallRuleResponse{
			Protocol: contabo.FirewallRuleResponseProtocol(rule.Protocol), DestPorts: rule.DestPorts, SrcCidr: rule.SrcCidr,
			Action: contabo.FirewallRuleResponseAction(rule.Action), Status: contabo.FirewallRuleResponseStatus(rule.Status),
		}
		if rule.DisplayName != nil {
			stored.DisplayName = *rule.DisplayName
		}
		f.Rules.Inbound = append(f.Rules.Inbound, stored)
	}
	// Contabo ends every firewall with this rule of its own, in this form (seen on
	// a real account).
	f.Rules.Inbound = append(f.Rules.Inbound, contabo.FirewallRuleResponse{
		DisplayName: "Block all traffic", Action: contabo.FirewallRuleResponseActionDrop, Status: contabo.FirewallRuleResponseStatusActive,
		DestPorts: []string{}, SrcCidr: contabo.SrcCidr{Ipv4: &[]string{}, Ipv6: &[]string{}},
	})
	for _, server := range f.servers {
		server.since = s.now()
	}
}

func (s *Server) firewallAnswer(f *firewallEntry) contabo.FirewallResponse {
	answer := f.FirewallResponse
	answer.InstanceStatus, answer.Instances = []contabo.InstanceStatusRepresentation{}, []contabo.InstanceDetails{}
	ids := []int64{}
	for id := range f.servers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		server := f.servers[id]
		status := contabo.InstanceStatusRepresentation{InstanceId: id, Status: contabo.Ok}
		switch {
		case server.stuck != "":
			status.Status = server.stuck
			if strings.HasPrefix(string(server.stuck), "error") {
				message := "The host does not answer"
				status.ErrorMessage = &message
			}
		case s.now().Before(server.since.Add(processing)):
			status.Status = contabo.Processing
		}
		answer.InstanceStatus = append(answer.InstanceStatus, status)
		details := contabo.InstanceDetails{
			InstanceId: id, DisplayName: "node", Name: "vmd" + strconv.FormatInt(id, 10), ProductId: "V153",
			RegionSlug: "EU", RegionName: "European Union", DataCenterSlug: "EU2", DataCenterName: "European Union 2",
			IpConfig: contabo.IpConfig1{
				V4: contabo.IpV42{Ip: "192.0.2.254", NetmaskCidr: 24, Gateway: "192.0.2.1"},
				V6: contabo.IpV6{Ip: "2001:db8::ffff", NetmaskCidr: 64, Gateway: "fe80::1"},
			},
		}
		if i, there := s.instances[id]; there {
			details.IpConfig.V4.Ip, details.IpConfig.V6.Ip = i.IpConfig.V4.Ip, i.IpConfig.V6.Ip
		}
		answer.Instances = append(answer.Instances, details)
	}
	return answer
}

// shuffled answers the same in another order: every list of a firewall is turned
// around in every second answer.
func (s *Server) shuffled(f contabo.FirewallResponse) contabo.FirewallResponse {
	s.answers++
	if s.answers%2 == 0 {
		return f
	}
	backwards := func(texts []string) []string {
		turned := slices.Clone(texts)
		slices.Reverse(turned)
		return turned
	}
	f.Rules.Inbound, f.InstanceStatus, f.Instances = slices.Clone(f.Rules.Inbound), slices.Clone(f.InstanceStatus), slices.Clone(f.Instances)
	slices.Reverse(f.Rules.Inbound)
	slices.Reverse(f.InstanceStatus)
	slices.Reverse(f.Instances)
	for i, rule := range f.Rules.Inbound {
		f.Rules.Inbound[i].DestPorts = backwards(rule.DestPorts)
		if rule.SrcCidr.Ipv4 != nil {
			turned := backwards(*rule.SrcCidr.Ipv4)
			f.Rules.Inbound[i].SrcCidr.Ipv4 = &turned
		}
	}
	return f
}

// wrongRule is why Contabo would not take the rules. That a rule may have 15 entries
// of ports is from its description, the form of a sender from how it was used.
func wrongRule(rules []contabo.FirewallRuleRequest) string {
	for _, r := range rules {
		if r.Action != contabo.FirewallRuleRequestActionAccept {
			return "only accept is supported"
		}
		if len(r.DestPorts) > 15 {
			return "destPorts must contain no more than 15 elements"
		}
		for _, senders := range []*[]string{r.SrcCidr.Ipv4, r.SrcCidr.Ipv6} {
			if senders == nil {
				continue
			}
			for _, sender := range *senders {
				if _, err := netip.ParsePrefix(sender); err != nil && sender != "AnyIPv4" && sender != "AnyIPv6" {
					return sender + " is not a network"
				}
			}
		}
	}
	return ""
}

func (s *Server) firewallRoutes() {
	handle := func(pattern string, do func(w http.ResponseWriter, r *http.Request, f *firewallEntry)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f := s.firewall(r.PathValue("firewallId"))
			if f == nil {
				writeError(w, http.StatusNotFound, "Firewall "+r.PathValue("firewallId")+" not found")
				return
			}
			do(w, r, f)
		})
	}

	// The filters by name and server are left out, and reported, so that no test
	// rests on one that was silently ignored.
	s.mux.HandleFunc("GET /v1/firewalls", func(w http.ResponseWriter, r *http.Request) {
		for name := range r.URL.Query() {
			if name != "page" && name != "size" {
				s.report("the stand-in does not know the filter " + name)
			}
		}
		found := []contabo.FirewallResponse{}
		for _, f := range s.firewalls {
			found = append(found, s.shuffled(s.firewallAnswer(f)))
		}
		writeJSON(w, http.StatusOK, paged(r, found))
	})
	s.mux.HandleFunc("POST /v1/firewalls", func(w http.ResponseWriter, r *http.Request) {
		var body contabo.CreateFirewallRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		var rules []contabo.FirewallRuleRequest
		if body.Rules != nil {
			rules = body.Rules.Inbound
		}
		if wrong := wrongRule(rules); wrong != "" {
			writeError(w, http.StatusBadRequest, wrong)
			return
		}
		description := ""
		if body.Description != nil {
			description = *body.Description
		}
		f := s.addFirewall(body.Name, description, contabo.FirewallResponseStatus(body.Status), rules)
		writeJSON(w, http.StatusCreated, wrapped(r, s.shuffled(s.firewallAnswer(f))))
	})
	handle("PUT /v1/firewalls/{firewallId}", func(w http.ResponseWriter, r *http.Request, f *firewallEntry) {
		var body contabo.PutFirewallRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		var rules []contabo.FirewallRuleRequest
		if body.Rules != nil {
			rules = body.Rules.Inbound
		}
		if wrong := wrongRule(rules); wrong != "" {
			writeError(w, http.StatusBadRequest, wrong)
			return
		}
		s.setRules(f, rules)
		writeJSON(w, http.StatusOK, wrapped(r, s.shuffled(s.firewallAnswer(f))))
	})
	handle("PATCH /v1/firewalls/{firewallId}", func(w http.ResponseWriter, r *http.Request, f *firewallEntry) {
		var body contabo.PatchFirewallRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Name != nil {
			f.Name = *body.Name
		}
		if body.Description != nil {
			f.Description = *body.Description
		}
		if body.Status != nil {
			f.Status = contabo.FirewallResponseStatus(*body.Status)
		}
		writeJSON(w, http.StatusOK, wrapped(r, s.shuffled(s.firewallAnswer(f))))
	})
	handle("POST /v1/firewalls/{firewallId}/instances/{instanceId}", func(w http.ResponseWriter, r *http.Request, f *firewallEntry) {
		id, _ := strconv.ParseInt(r.PathValue("instanceId"), 10, 64)
		if _, there := s.instances[id]; !there {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Instance %d not found", id))
			return
		}
		if _, there := f.servers[id]; there {
			writeError(w, http.StatusConflict, "Instance is already assigned to the firewall")
			return
		}
		f.servers[id] = &onFirewall{since: s.now()}
		writeJSON(w, http.StatusCreated, map[string]any{"_links": map[string]string{
			"self": r.URL.Path, "firewall": "/v1/firewalls/" + f.FirewallId, "instance": fmt.Sprintf("/v1/compute/instances/%d", id),
		}})
	})
}
