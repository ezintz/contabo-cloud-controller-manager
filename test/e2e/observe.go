package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/controller"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// state is what the API server says at one moment.
type state struct {
	at          time.Time
	nodes       []corev1.Node
	workload    []corev1.Pod
	storage     []corev1.Pod
	copies      []corev1.Pod // of the controller
	attachments []storagev1.VolumeAttachment
	leases      map[string]string // name to holder
}

func (s state) node(name string) corev1.Node {
	for _, n := range s.nodes {
		if n.Name == name {
			return n
		}
	}
	return corev1.Node{}
}

func (s state) ready(name string) corev1.ConditionStatus {
	for _, c := range s.node(name).Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status
		}
	}
	return ""
}

func (s state) tainted(name string) bool {
	return slices.ContainsFunc(s.node(name).Spec.Taints, func(t corev1.Taint) bool { return t.Key == fence.TaintKey })
}

// fenced is whether anything of a fence is written on the node.
func (s state) fenced(name string) bool {
	for key := range s.node(name).Annotations {
		if strings.HasPrefix(key, fence.AnnotationPrefix+"fence-") && key != fence.AnnotationPrefix+"fence-ended" {
			return true
		}
	}
	return false
}

func (s state) pod(uid string) *corev1.Pod {
	for i := range s.workload {
		if string(s.workload[i].UID) == uid {
			return &s.workload[i]
		}
	}
	return nil
}

// newest is the pod of an app that is not the old one.
func (s state) newest(app, old string) *corev1.Pod {
	for i, p := range s.workload {
		if p.Labels["app"] == app && string(p.UID) != old && p.DeletionTimestamp == nil {
			return &s.workload[i]
		}
	}
	return nil
}

func (s state) attached(volume, node string) bool {
	return slices.ContainsFunc(s.attachments, func(a storagev1.VolumeAttachment) bool {
		return a.Spec.NodeName == node && a.Spec.Source.PersistentVolumeName != nil && *a.Spec.Source.PersistentVolumeName == volume
	})
}

func podReady(p *corev1.Pod) bool {
	return p != nil && p.DeletionTimestamp == nil && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// leader is the pod that holds the controller's lease, or nil when that pod is gone.
func (s state) leader() *corev1.Pod {
	holder, _, _ := strings.Cut(s.leases[controller.Name], "_")
	for i, p := range s.copies {
		if p.Name == holder {
			return &s.copies[i]
		}
	}
	return nil
}

// observer asks the API server twice a second and notes when something was first
// seen. All times are this computer's, so that they compare with those of the
// stand-in.
type observer struct {
	client kubernetes.Interface

	mu     sync.Mutex
	last   state
	down   time.Time // since when the API server does not answer; zero while it does
	marks  *marks
	alerts map[string]bool // "reason node" seen in the metrics of a leader
	pauses []string        // when this computer slept
}

// marks notes when each thing first was so.
type marks struct {
	from  time.Time
	names []string
	is    map[string]func(state) bool
	seen  map[string]time.Time
}

func (o *observer) run(ctx context.Context) {
	previous := time.Now().Round(0)
	for round := 0; ctx.Err() == nil; round++ {
		now := time.Now().Round(0)
		if gap := now.Sub(previous); gap > 20*time.Second {
			o.mu.Lock()
			o.pauses = append(o.pauses, fmt.Sprintf("%s for %s", previous.Format(time.TimeOnly), gap.Round(time.Second)))
			o.mu.Unlock()
			log.Printf("nothing was observed for %s: did this computer sleep?", gap)
		}
		previous = now
		s, err := o.read(ctx)
		o.mu.Lock()
		if err != nil {
			if o.down.IsZero() {
				o.down = time.Now()
			}
		} else {
			o.down, o.last = time.Time{}, s
			if o.marks != nil {
				for _, name := range o.marks.names {
					if _, seen := o.marks.seen[name]; !seen && o.marks.is[name](s) {
						o.marks.seen[name] = s.at
						log.Printf("  %6.1f s  %s", s.at.Sub(o.marks.from).Seconds(), name)
					}
				}
			}
		}
		o.mu.Unlock()
		if err == nil && round%10 == 0 {
			o.readAlerts(ctx, s)
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (o *observer) read(ctx context.Context) (state, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s := state{leases: map[string]string{}}
	nodes, err := o.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	pods, err := o.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	copies, err := o.client.CoreV1().Pods(system).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + controller.Name})
	if err != nil {
		return s, err
	}
	attachments, err := o.client.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	leases, err := o.client.CoordinationV1().Leases(system).List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	s.at, s.nodes, s.copies, s.attachments = time.Now(), nodes.Items, copies.Items, attachments.Items
	for _, p := range pods.Items {
		if p.Labels["app"] == "storage" {
			s.storage = append(s.storage, p)
		} else {
			s.workload = append(s.workload, p)
		}
	}
	for _, l := range leases.Items {
		if holder := l.Spec.HolderIdentity; holder != nil {
			s.leases[l.Name] = *holder
		}
	}
	return s, nil
}

func (o *observer) metrics(ctx context.Context, pod string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	text, _ := o.client.CoreV1().RESTClient().Get().Namespace(system).Resource("pods").Name("https:" + pod + ":10258").
		SubResource("proxy").Suffix("metrics").DoRaw(ctx)
	return string(text)
}

var alertLine = regexp.MustCompile(`(?m)^contabo_ccm_alert\{node="([^"]*)",reason="([^"]*)"\} 1`)

func (o *observer) readAlerts(ctx context.Context, s state) {
	leader := s.leader()
	if leader == nil || !podReady(leader) {
		return
	}
	for _, found := range alertLine.FindAllStringSubmatch(o.metrics(ctx, leader.Name), -1) {
		o.mu.Lock()
		o.alerts[found[2]+" "+found[1]] = true
		o.mu.Unlock()
	}
}

func (o *observer) now() state {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.last
}

// answers is whether the API server answered the last question.
func (o *observer) answers() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.down.IsZero()
}

// watch forgets the marks and alerts of the last case.
func (o *observer) watch(m *marks) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m.seen = map[string]time.Time{}
	o.marks, o.alerts = m, map[string]bool{}
}

func (o *observer) when(name string) (time.Time, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.marks == nil {
		return time.Time{}, false
	}
	if _, known := o.marks.is[name]; !known {
		panic("nobody watches for " + name)
	}
	at, seen := o.marks.seen[name]
	return at, seen
}

func (o *observer) alerted(reason string, s *server) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.alerts[reason+" "+s.name]
}

func (o *observer) allAlerts() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var all []string
	for a := range o.alerts {
		all = append(all, a)
	}
	slices.Sort(all)
	return all
}
