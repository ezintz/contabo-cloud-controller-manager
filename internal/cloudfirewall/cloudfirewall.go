// Package cloudfirewall reads and changes firewalls through Contabo's API. It has
// no way to take a server off a firewall or to delete one, on purpose: a server
// on no firewall is open on every port.
package cloudfirewall

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

type Backend interface {
	// List returns every firewall of the account, or an error when there is any
	// doubt about the answer.
	List(ctx context.Context) ([]firewall.Firewall, error)
	// An error from the calls below leaves open whether they took effect.
	Create(ctx context.Context, name, description string, rules []firewall.Rule) error
	WriteRules(ctx context.Context, id string, rules []firewall.Rule) error
	Activate(ctx context.Context, id string) error
	Assign(ctx context.Context, id string, instanceID int64) error
}

// LoginError says that a person has to change the login or its rights.
type LoginError struct {
	// Missing means that there is no login to try.
	Missing bool
	Text    string
}

func (e *LoginError) Error() string { return e.Text }

// FromFiles uses a login that is read from a directory again before every call. It
// is a login of its own, so that the one that stops servers needs no right to
// open ports, and it must not share a client with the part that stops servers:
// calls wait for a login that is under way.
type FromFiles struct {
	Dir     string
	Options contabo.Options // everything but the credentials
	Timeout time.Duration   // for one call
	Limit   *rate.Limiter   // of the calls, none when nil

	mu     sync.Mutex
	used   contabo.Credentials
	client contabo.ClientWithResponsesInterface
}

var _ Backend = (*FromFiles)(nil)

// NewLimit allows a small burst, such as creating a firewall and putting its
// servers on it, and then a call every two seconds.
func NewLimit() *rate.Limiter { return rate.NewLimiter(0.5, 20) }

// OwnTransport keeps these calls off the connections of the part that stops
// servers.
func OwnTransport() *http.Client {
	if shared, ok := http.DefaultTransport.(*http.Transport); ok {
		return &http.Client{Transport: shared.Clone()}
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
}

func (f *FromFiles) open() (contabo.ClientWithResponsesInterface, contabo.Credentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	login, err := power.ReadLogin(f.Dir)
	if err != nil {
		return nil, login, &LoginError{Missing: true, Text: "the login for the firewall is missing: " + err.Error()}
	}
	if f.client == nil || login != f.used {
		options := f.Options
		options.Credentials = login
		client, err := contabo.New(options)
		if err != nil {
			return nil, login, err
		}
		f.client, f.used = client, login
	}
	return f.client, login, nil
}

// call runs one call with a limit in time and keeps the login out of its error.
func (f *FromFiles) call(ctx context.Context, what string, do func(ctx context.Context, client contabo.ClientWithResponsesInterface) error) error {
	client, login, err := f.open()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, f.Timeout)
	defer cancel()
	if f.Limit != nil {
		if err := f.Limit.Wait(ctx); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	if err = do(ctx, client); err == nil {
		return nil
	}
	text := power.WithoutSecrets(what+": "+err.Error(), login)
	if contabo.IsRefused(err) {
		return &LoginError{Text: text}
	}
	return errors.New(text)
}

func (f *FromFiles) List(ctx context.Context) ([]firewall.Firewall, error) {
	total := 0
	listed, err := contabo.All(func(page, size *int64) ([]contabo.ListFirewallResponseData, contabo.PaginationMeta, error) {
		var items []contabo.ListFirewallResponseData
		var meta contabo.PaginationMeta
		err := f.call(ctx, "listing the firewalls", func(ctx context.Context, client contabo.ClientWithResponsesInterface) error {
			reply, err := client.RetrieveFirewallListWithResponse(ctx, &contabo.RetrieveFirewallListParams{Page: page, Size: size})
			if err != nil {
				return err
			}
			if reply.JSON200 == nil || reply.JSON200.Data == nil {
				return errors.New("Contabo answered " + reply.Status() + " without a list")
			}
			items, meta = reply.JSON200.Data, reply.JSON200.UnderscorePagination
			total = int(meta.TotalElements)
			return nil
		})
		return items, meta, err
	})
	if err != nil {
		return nil, err
	}
	// A list with a gap could hide the controller's own firewall, and a second one
	// would be created.
	if len(listed) != total {
		return nil, fmt.Errorf("listing the firewalls: Contabo speaks of %d and lists %d", total, len(listed))
	}
	all := make([]firewall.Firewall, 0, len(listed))
	for _, one := range listed {
		f, err := read(one)
		if err != nil {
			return nil, fmt.Errorf("listing the firewalls: %w", err)
		}
		if slices.ContainsFunc(all, func(other firewall.Firewall) bool { return other.ID == f.ID }) {
			return nil, fmt.Errorf("listing the firewalls: Contabo lists %s twice", f.ID)
		}
		all = append(all, f)
	}
	return all, nil
}

// read refuses what the description does not know, instead of guessing.
func read(got contabo.ListFirewallResponseData) (firewall.Firewall, error) {
	f := firewall.Firewall{ID: got.FirewallId, Name: got.Name, Description: got.Description}
	switch got.Status {
	case contabo.ListFirewallResponseDataStatusActive:
		f.Active = true
	case contabo.ListFirewallResponseDataStatusInactive:
	default:
		return f, fmt.Errorf("firewall %q has the status %q", got.FirewallId, got.Status)
	}
	if got.FirewallId == "" || got.Rules.Inbound == nil || got.InstanceStatus == nil {
		return f, fmt.Errorf("the answer about firewall %q (%q) is incomplete", got.FirewallId, got.Name)
	}
	for _, r := range got.Rules.Inbound {
		rule := firewall.CloudRule{Protocol: string(r.Protocol), Ports: r.DestPorts}
		switch r.Action {
		case contabo.FirewallRuleResponseActionAccept:
			rule.Accept = true
		case contabo.FirewallRuleResponseActionDrop:
		default:
			return f, fmt.Errorf("firewall %s has a rule with the action %q", got.FirewallId, r.Action)
		}
		switch r.Status {
		case contabo.FirewallRuleResponseStatusActive:
			rule.Active = true
		case contabo.FirewallRuleResponseStatusInactive:
		default:
			return f, fmt.Errorf("firewall %s has a rule with the status %q", got.FirewallId, r.Status)
		}
		for _, senders := range []*[]string{r.SrcCidr.Ipv4, r.SrcCidr.Ipv6} {
			if senders != nil {
				rule.Senders = append(rule.Senders, *senders...)
			}
		}
		f.Rules = append(f.Rules, rule)
	}
	// Contabo lists the servers twice: here with their status, there with their
	// addresses.
	for _, s := range got.InstanceStatus {
		server := firewall.OnFirewall{InstanceID: s.InstanceId, Status: string(s.Status)}
		if s.ErrorMessage != nil {
			server.Error = *s.ErrorMessage
		}
		for _, details := range got.Instances {
			if details.InstanceId != s.InstanceId {
				continue
			}
			for _, text := range []string{details.IpConfig.V4.Ip, details.IpConfig.V6.Ip} {
				if address, err := netip.ParseAddr(text); err == nil {
					server.Addresses = append(server.Addresses, address)
				}
			}
		}
		f.Servers = append(f.Servers, server)
	}
	return f, nil
}

func request(rules []firewall.Rule) *contabo.RulesRequest {
	all := &contabo.RulesRequest{Inbound: []contabo.FirewallRuleRequest{}}
	name := "Kubernetes Services"
	for _, r := range rules {
		ipv4, ipv6 := []string{}, []string{}
		for _, sender := range r.Senders {
			if sender.Addr().Is4() {
				ipv4 = append(ipv4, sender.String())
			} else {
				ipv6 = append(ipv6, sender.String())
			}
		}
		all.Inbound = append(all.Inbound, contabo.FirewallRuleRequest{
			Protocol: contabo.FirewallRuleRequestProtocol(r.Protocol), DestPorts: r.Ports, SrcCidr: contabo.SrcCidr{Ipv4: &ipv4, Ipv6: &ipv6},
			Action: contabo.FirewallRuleRequestActionAccept, Status: contabo.FirewallRuleRequestStatusActive, DisplayName: &name,
		})
	}
	return all
}

func (f *FromFiles) Create(ctx context.Context, name, description string, rules []firewall.Rule) error {
	return f.call(ctx, "creating the firewall", func(ctx context.Context, client contabo.ClientWithResponsesInterface) error {
		reply, err := client.CreateFirewallWithResponse(ctx, &contabo.CreateFirewallParams{}, contabo.CreateFirewallRequest{
			Name: name, Description: &description, Status: contabo.CreateFirewallRequestStatusActive, Rules: request(rules),
		})
		if err == nil && (reply.JSON201 == nil || len(reply.JSON201.Data) != 1) {
			err = errors.New("Contabo answered " + reply.Status() + " without a firewall")
		}
		return err
	})
}

func (f *FromFiles) WriteRules(ctx context.Context, id string, rules []firewall.Rule) error {
	return f.call(ctx, "writing the rules", func(ctx context.Context, client contabo.ClientWithResponsesInterface) error {
		reply, err := client.PutFirewallWithResponse(ctx, id, &contabo.PutFirewallParams{}, contabo.PutFirewallRequest{Rules: request(rules)})
		if err != nil {
			return err
		}
		if reply.JSON200 == nil {
			return errors.New("Contabo answered " + reply.Status() + " without a firewall")
		}
		return about(id, reply.JSON200.Data)
	})
}

func (f *FromFiles) Activate(ctx context.Context, id string) error {
	return f.call(ctx, "switching the firewall on", func(ctx context.Context, client contabo.ClientWithResponsesInterface) error {
		active := contabo.PatchFirewallRequestStatusActive
		reply, err := client.PatchFirewallWithResponse(ctx, id, &contabo.PatchFirewallParams{}, contabo.PatchFirewallRequest{Status: &active})
		if err != nil {
			return err
		}
		if reply.JSON200 == nil {
			return errors.New("Contabo answered " + reply.Status() + " without a firewall")
		}
		return about(id, reply.JSON200.Data)
	})
}

func about(id string, answer []contabo.FirewallResponse) error {
	if len(answer) != 1 || answer[0].FirewallId != id {
		return fmt.Errorf("the answer is not about the firewall %s", id)
	}
	return nil
}

func (f *FromFiles) Assign(ctx context.Context, id string, instanceID int64) error {
	return f.call(ctx, fmt.Sprintf("putting server %d on the firewall", instanceID), func(ctx context.Context, client contabo.ClientWithResponsesInterface) error {
		reply, err := client.AssignInstanceFirewallWithResponse(ctx, id, instanceID, &contabo.AssignInstanceFirewallParams{})
		if err == nil && reply.JSON201 == nil {
			err = errors.New("Contabo answered " + reply.Status() + " without saying what it did")
		}
		return err
	})
}
