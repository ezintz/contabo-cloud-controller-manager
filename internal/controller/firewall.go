package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/cloudfirewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
)

const (
	// Steps follow each other no faster, however often Services change.
	firewallPause = 2 * time.Second
	// After the first failure; each further one doubles it, up to CompareEvery.
	firewallRetry = 15 * time.Second
	// A login that is missing costs no call, so it can be looked for more often.
	firewallNoLogin = time.Minute
	// So many failures in a row are more than a hiccup and are told on Services.
	firewallFailures = 3
)

type FirewallOptions struct {
	Config  firewall.Config
	Backend cloudfirewall.Backend
	Client  kubernetes.Interface
	Events  record.EventRecorder
	Metrics *FirewallMetrics
	Now     func() time.Time // time.Now when nil
}

// Firewall does what internal/firewall decides. It shares nothing with the
// Controller that a call could wait for, and it never ends the process or makes
// its copy give up leadership: lost nodes matter more than ports.
type Firewall struct {
	FirewallOptions
	memory   firewall.Memory
	failures int
	said     map[string]time.Time
}

func NewFirewall(o FirewallOptions) *Firewall {
	if o.Now == nil {
		o.Now = time.Now
	}
	o.Metrics.lead()
	return &Firewall{FirewallOptions: o, said: map[string]time.Time{}}
}

// Run takes steps until ctx ends.
func (c *Firewall) Run(ctx context.Context) {
	changed := c.watch(ctx)
	for {
		again, failed := c.safely(ctx)
		early := changed
		if failed {
			early = nil
		}
		if !wait(ctx, nil, firewallPause) || !wait(ctx, early, again-firewallPause) {
			return
		}
	}
}

// watch tells when a Service that asks, or did, has changed. It is only a bell: every
// step lists the Services anew, so nothing rests on a cache that is behind, and
// without the bell a change is seen at the next comparison.
func (c *Firewall) watch(ctx context.Context) <-chan struct{} {
	changed := make(chan struct{}, 1)
	ring := func(objects ...any) {
		for _, object := range objects {
			if gone, ok := object.(cache.DeletedFinalStateUnknown); ok {
				object = gone.Obj
			}
			if s, ok := object.(*corev1.Service); ok && s.Annotations[firewall.Annotation] != "" {
				select {
				case changed <- struct{}{}:
				default:
				}
				return
			}
		}
	}
	// Something may write to a Service all the time without changing what it asks for.
	update := func(before, now any) {
		old, ok1 := before.(*corev1.Service)
		fresh, ok2 := now.(*corev1.Service)
		if ok1 && ok2 && !reflect.DeepEqual(translate(old), translate(fresh)) {
			ring(old, fresh)
		}
	}
	factory := informers.NewSharedInformerFactoryWithOptions(c.Client, 0, informers.WithTransform(func(object any) (any, error) {
		if s, ok := object.(*corev1.Service); ok {
			s.ManagedFields = nil
		}
		return object, nil
	}))
	_, err := factory.Core().V1().Services().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(now any) { ring(now) }, UpdateFunc: update, DeleteFunc: func(gone any) { ring(gone) },
	})
	if err != nil {
		klog.ErrorS(err, "Services are not watched; changes are seen only at the regular comparison")
		return changed
	}
	factory.Start(ctx.Done())
	return changed
}

// safely keeps a mistake in this part from ending the process, which would also
// end the watch over lost nodes.
func (c *Firewall) safely(ctx context.Context) (again time.Duration, failed bool) {
	defer func() {
		if problem := recover(); problem != nil {
			klog.ErrorS(nil, "Needs attention: the firewall controller hit a mistake in its own code and goes on", "problem", problem, "stack", string(debug.Stack()))
			c.Metrics.acted("step", "panic")
			again, failed = c.Config.CompareEvery, true
		}
	}()
	return c.Step(ctx)
}

// Step compares once, does the next thing and returns when to go on. After a
// failure that time holds whatever changes in the cluster.
func (c *Firewall) Step(ctx context.Context) (again time.Duration, failed bool) {
	in := firewall.Input{Config: c.Config, Memory: c.memory}
	var err error
	if in.Services, err = c.services(ctx); err != nil {
		klog.ErrorS(err, "The Services cannot be listed; no rule is changed")
	} else {
		in.ServicesKnown = true
		in.Firewalls, err = c.Backend.List(ctx)
		in.FirewallsKnown = err == nil
	}
	if ctx.Err() != nil {
		return 0, false
	}
	in.Now = c.Now()
	d := firewall.Decide(in)
	c.memory = d.Memory
	if err != nil && in.ServicesKnown {
		d.Problems = append(d.Problems, problemOf(err))
	}
	c.show(d, in.FirewallsKnown)
	if err == nil && d.Next != nil {
		if err = c.do(ctx, *d.Next); err != nil {
			problem := problemOf(err)
			c.Metrics.changed(problem.Kind)
			c.tellProblem(d, problem)
		} else {
			c.Metrics.changed("")
		}
	}
	if err != nil {
		return c.afterFailure(err), true
	}
	c.failures = 0
	if d.Next != nil {
		return firewallPause, false
	}
	return max(d.Again, firewallPause), false
}

func (c *Firewall) afterFailure(err error) time.Duration {
	var login *cloudfirewall.LoginError
	if errors.As(err, &login) {
		if login.Missing {
			return min(firewallNoLogin, c.Config.CompareEvery)
		}
		// Trying a login again and again could get the API user locked.
		return c.Config.CompareEvery
	}
	c.failures++
	return min(firewallRetry<<min(c.failures-1, 10), c.Config.CompareEvery)
}

func problemOf(err error) firewall.Problem {
	var login *cloudfirewall.LoginError
	if errors.As(err, &login) {
		return firewall.Problem{Kind: firewall.ProblemLogin, Text: "ports are neither opened nor closed: " + err.Error()}
	}
	return firewall.Problem{Kind: firewall.ProblemContabo, Text: "ports may not be opened or closed: " + err.Error()}
}

// services asks the API server, which answers with what a majority of etcd agrees
// on when the request names no resource version.
func (c *Firewall) services(ctx context.Context) ([]firewall.Service, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	list, err := c.Client.CoreV1().Services(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var found []firewall.Service
	for i := range list.Items {
		if _, asks := list.Items[i].Annotations[firewall.Annotation]; asks {
			found = append(found, translate(&list.Items[i]))
		}
	}
	return found, nil
}

func translate(s *corev1.Service) firewall.Service {
	f := firewall.Service{
		Namespace: s.Namespace, Name: s.Name, UID: string(s.UID), Annotation: s.Annotations[firewall.Annotation],
		LoadBalancer: s.Spec.Type == corev1.ServiceTypeLoadBalancer, Deleting: s.DeletionTimestamp != nil,
		Senders: s.Spec.LoadBalancerSourceRanges,
		IPv4:    slices.Contains(s.Spec.IPFamilies, corev1.IPv4Protocol), IPv6: slices.Contains(s.Spec.IPFamilies, corev1.IPv6Protocol),
	}
	// Kubernetes itself still takes the ranges from this old annotation when the
	// field is empty. Ignoring it would open to everybody what somebody has
	// restricted.
	if old := strings.TrimSpace(s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey]); len(f.Senders) == 0 && old != "" {
		f.Senders = strings.Split(old, ",")
	}
	for _, p := range s.Spec.Ports {
		protocol := p.Protocol
		if protocol == "" {
			protocol = corev1.ProtocolTCP
		}
		f.Ports = append(f.Ports, firewall.ServicePort{Protocol: string(protocol), Port: p.Port})
	}
	return f
}

func (c *Firewall) do(ctx context.Context, s firewall.Step) error {
	var err error
	switch s.Action {
	case firewall.ActionCreate:
		err = c.Backend.Create(ctx, c.Config.Name, firewall.Description(c.Config.Cluster), s.Rules)
	case firewall.ActionWriteRules:
		err = c.Backend.WriteRules(ctx, s.FirewallID, s.Rules)
	case firewall.ActionActivate:
		err = c.Backend.Activate(ctx, s.FirewallID)
	case firewall.ActionAssign:
		err = c.Backend.Assign(ctx, s.FirewallID, c.Config.Servers[s.Node].InstanceID)
	default:
		err = fmt.Errorf("nobody has written how to do %q", s.Action)
	}
	c.memory.Took(s, err == nil, c.Now())
	if err != nil {
		c.Metrics.acted(string(s.Action), "failed")
		return err
	}
	c.Metrics.acted(string(s.Action), "done")
	klog.InfoS("Firewall changed at Contabo", "action", s.Action, "text", s.Text)
	if s.Action == firewall.ActionAssign {
		c.event(nodeReference(s.Node), corev1.EventTypeNormal, "FirewallServerAssigned", "Contabo accepted: "+s.Text)
	}
	return nil
}

var serverEvents = map[firewall.ServerState]string{
	firewall.ServerFailed:          "FirewallNotInEffect",
	firewall.ServerNoOtherFirewall: "FirewallNotAssigned",
	firewall.ServerOnlyFirewall:    "FirewallIsOnlyOne",
	firewall.ServerWrong:           "FirewallWrongServer",
}

// show brings a decision to where a person can see it: metrics always, logs and
// events when it is news.
func (c *Firewall) show(d firewall.Decision, compared bool) {
	c.Metrics.see(d, compared, c.Now())
	for _, r := range d.Refused {
		c.tellOnce(serviceReference(r.Service), corev1.EventTypeWarning, "FirewallPortRefused", r.Text, r.Text)
	}
	for _, p := range d.Problems {
		c.tellProblem(d, p)
	}
	for node, server := range d.Servers {
		reason, bad := serverEvents[server.State]
		if bad && (server.State != firewall.ServerNoOtherFirewall || len(d.Asking) > 0) {
			c.tellOnce(nodeReference(node), corev1.EventTypeWarning, reason, string(server.State), server.Text)
		}
	}
	for _, s := range d.Would {
		text := "dry run, would " + s.Text
		c.logOnce("dry run", text, "Firewall", "text", text)
		if s.Action == firewall.ActionAssign {
			c.tellOnce(nodeReference(s.Node), corev1.EventTypeNormal, "FirewallDryRun", text, text)
		}
		c.tellOpened(d, s.Opens, "FirewallDryRun", "dry run, would open ")
	}
	if d.Next != nil {
		c.tellOpened(d, d.Next.Opens, "FirewallOpening", "asking Contabo to open ")
	}
}

func (c *Firewall) tellOpened(d firewall.Decision, opens []firewall.Opening, reason, text string) {
	for _, a := range d.Asking {
		var own []firewall.Opening
		for _, o := range a.Openings {
			if slices.Contains(opens, o) {
				own = append(own, o)
			}
		}
		if len(own) > 0 {
			what := fmt.Sprintf("%s%s in the firewall %q", text, firewall.List(own), c.Config.Name)
			c.tellOnce(serviceReference(a.Service), corev1.EventTypeNormal, reason, what, what)
		}
	}
}

// tellProblem tells it on the Services that wait for their ports, because the
// firewall has no object in the cluster.
func (c *Firewall) tellProblem(d firewall.Decision, p firewall.Problem) {
	c.logOnce(string(p.Kind), string(p.Kind), "Needs attention: firewall", "problem", p.Kind, "text", p.Text)
	if p.Kind == firewall.ProblemContabo && c.failures < firewallFailures {
		return
	}
	for _, a := range d.Asking {
		c.tellOnce(serviceReference(a.Service), corev1.EventTypeWarning, "FirewallNotChanged", string(p.Kind), p.Text)
	}
}

func serviceReference(s firewall.Service) *corev1.ObjectReference {
	return &corev1.ObjectReference{APIVersion: "v1", Kind: "Service", Namespace: s.Namespace, Name: s.Name, UID: types.UID(s.UID)}
}

// nodeReference uses the name as the UID, as kubelets do; `kubectl describe node`
// looks for both.
func nodeReference(name string) *corev1.ObjectReference {
	return &corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: name, UID: types.UID(name)}
}

// news is whether something was not said within the last half hour.
func (c *Firewall) news(key string) bool {
	now := c.Now()
	for old, at := range c.said {
		if now.Sub(at) >= repeatAfter {
			delete(c.said, old)
		}
	}
	if _, before := c.said[key]; before {
		return false
	}
	c.said[key] = now
	return true
}

func (c *Firewall) logOnce(topic, key, message string, more ...any) {
	if c.news("log\n" + topic + "\n" + key) {
		klog.InfoS(message, more...)
	}
}

// tellOnce takes a key beside the text, because an error has a new request id in it
// every time.
func (c *Firewall) tellOnce(about *corev1.ObjectReference, kind, reason, key, text string) {
	if !c.news(strings.Join([]string{about.Kind, string(about.UID), reason, key}, "\n")) {
		return
	}
	klog.InfoS("Firewall", "kind", about.Kind, "object", klog.KRef(about.Namespace, about.Name), "reason", reason, "text", text)
	c.event(about, kind, reason, text)
}

func (c *Firewall) event(about *corev1.ObjectReference, kind, reason, text string) {
	// Kubernetes refuses a longer message.
	const longest = 1000
	if len(text) > longest {
		text = strings.ToValidUTF8(text[:longest], "") + " ..."
	}
	c.Events.Event(about, kind, reason, text)
}
