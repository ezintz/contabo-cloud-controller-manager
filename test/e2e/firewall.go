package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
)

const (
	firewallSecret = "contabo-firewall-login"
	firewallName   = "contabo-ccm-e2e"
	// Long enough to make the Service again within it, also on a busy computer.
	closeDelay = 40 * time.Second
)

// firewallOf is a firewall as the stand-in has it now.
func (c *contaboHost) firewallOf(is func(contabo.FirewallResponse) bool) *contabo.FirewallResponse {
	for _, f := range c.fake.Firewalls() {
		if is(f) {
			return &f
		}
	}
	return nil
}

// opened lists the ports the controller's firewall accepts on every server, once its
// rules are in effect there.
func (c *contaboHost) opened() []string {
	f := c.firewallOf(func(f contabo.FirewallResponse) bool { return f.Name == firewallName })
	if f == nil || len(f.InstanceStatus) != len(c.servers) ||
		slices.ContainsFunc(f.InstanceStatus, func(s contabo.InstanceStatusRepresentation) bool { return s.Status != contabo.Ok }) {
		return nil
	}
	var all []string
	for _, r := range f.Rules.Inbound {
		if r.Action == contabo.FirewallRuleResponseActionAccept {
			for _, port := range r.DestPorts {
				all = append(all, string(r.Protocol)+" "+port)
			}
		}
	}
	return all
}

func (e *test) shop(ctx context.Context) error {
	_, err := e.client.CoreV1().Services(namespace).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Annotations: map[string]string{firewall.Annotation: "true"}},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Selector: map[string]string{"app": "shop"}, Ports: []corev1.ServicePort{
			{Name: "https", Port: 443, Protocol: corev1.ProtocolTCP}, {Name: "api", Port: 6443, Protocol: corev1.ProtocolTCP}}},
	}, metav1.CreateOptions{})
	return err
}

func (e *test) firewall(ctx context.Context, r *result) (failure error) {
	theirs := func() string {
		f := e.contabo.firewallOf(func(f contabo.FirewallResponse) bool { return f.FirewallId == e.contabo.theirs })
		if f == nil {
			return "gone"
		}
		return fmt.Sprint(f.Name, f.Description, f.Status, f.Rules, f.Instances)
	}
	before := theirs()
	began := time.Now()
	// The next case gets the chart without this part again.
	defer func() { e.dryRun = nil }()
	if err := e.release(ctx, true, "--set=firewall.enabled=true,firewall.dryRun=false,firewall.clusterName=e2e,firewall.credentialsSecret="+firewallSecret+
		",firewall.closeDelay="+closeDelay.String()+",firewall.allow[0].protocol=tcp,firewall.allow[0].ports=443"); err != nil {
		return err
	}

	r.fault = time.Now()
	if err := e.shop(ctx); err != nil {
		return err
	}
	there := true
	defer func() {
		if there && failure != nil {
			_ = e.client.CoreV1().Services(namespace).Delete(context.WithoutCancel(ctx), "shop", metav1.DeleteOptions{})
		}
	}()
	isOpen := func() bool { return slices.Contains(e.contabo.opened(), "tcp 443") }
	if err := e.eventually(ctx, "tcp 443 is open on all servers", 2*time.Minute, isOpen); err != nil {
		return err
	}
	r.row("tcp 443 is accepted and in effect on all servers", time.Now())

	refused := `contabo_ccm_firewall_refused{namespace="` + namespace + `",port="6443",protocol="TCP",reason="not-allowed",service="shop"} 1`
	r.check(e.eventually(ctx, "metric", 30*time.Second, func() bool { return strings.Contains(e.leadersMetrics(ctx), refused) }) == nil, "the metric reports tcp 6443 as refused")
	r.check(e.eventually(ctx, "event", 30*time.Second, func() bool {
		events, err := e.client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Service,involvedObject.name=shop"})
		return err == nil && slices.ContainsFunc(events.Items, func(one corev1.Event) bool {
			return one.Reason == "FirewallPortRefused" && strings.Contains(one.Message, "6443")
		})
	}) == nil, "an event on the Service says that tcp 6443 is refused")

	remove := func() (time.Time, error) {
		return time.Now(), e.client.CoreV1().Services(namespace).Delete(ctx, "shop", metav1.DeleteOptions{})
	}
	writes := e.contabo.fake.Calls("putFirewall")
	if _, err := remove(); err != nil {
		return err
	}
	if err := pause(ctx, closeDelay/4); err != nil {
		return err
	}
	if err := e.shop(ctx); err != nil {
		return err
	}
	for end := time.Now().Add(closeDelay * 3 / 2); time.Now().Before(end); {
		if !isOpen() {
			r.check(false, "a Service that is made again within the delay keeps its port open")
			break
		}
		if err := pause(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	r.check(e.contabo.fake.Calls("putFirewall") == writes, "no rule was written for a Service that was made again within the delay")

	gone, err := remove()
	if err != nil {
		return err
	}
	there = false
	r.row("the Service is deleted for good", gone)
	own := func() *contabo.FirewallResponse {
		return e.contabo.firewallOf(func(f contabo.FirewallResponse) bool { return f.Name == firewallName })
	}
	// Contabo's own rule, which drops the rest, is always there.
	closed := func() bool { f := own(); return f != nil && len(f.Rules.Inbound) == 1 }
	if err := e.eventually(ctx, "tcp 443 is closed", closeDelay+2*time.Minute, closed); err != nil {
		return err
	}
	took := time.Since(gone)
	r.row("tcp 443 is closed", time.Now())
	r.check(took >= closeDelay, "it was closed %.0f seconds after the Service, not before the delay of %s", took.Seconds(), closeDelay)

	r.check(len(own().Instances) == len(e.servers), "the controller's firewall stays, with all servers on it")
	r.check(theirs() == before, "the firewall somebody else manages is as it was, with all servers on it")
	stops, _ := e.contabo.since(began, nil)
	r.check(len(stops) == 0, "no server was stopped")
	return nil
}
