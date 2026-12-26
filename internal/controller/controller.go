// Package controller does in a real cluster what internal/fence decides: it
// reads the nodes, asks for the next step, writes it down, does it and asks
// again. It holds no rule of its own about when to act.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

const (
	// The first look after an action; the cluster needs a moment to show it.
	afterAction = 5 * time.Second
	// After a write that somebody else's change got ahead of.
	afterConflict = time.Second
	// After the cluster could not be read or written.
	afterFailure = 15 * time.Second
	// The longest pause: waits also end when nothing in the cluster changes.
	longestPause = time.Minute

	readTimeout = 10 * time.Second
	// A step takes well under a minute, so a loop this late is stuck.
	stuckAfter = 5 * time.Minute
)

type Options struct {
	Config  fence.Config
	Self    string // the node this copy runs on
	Backend power.Backend
	Client  kubernetes.Interface
	Events  record.EventRecorder
	Metrics *Metrics

	// ActWithin limits a write together with the call to Contabo it allows. It
	// has to be shorter than the time between this copy's last chance to renew
	// its leadership and the moment another copy may take over, so that a stop
	// never happens under two leaders.
	ActWithin time.Duration

	// GiveUp ends this copy's leadership. No step follows it.
	GiveUp func(reason string)

	Now func() time.Time // time.Now when nil
}

// Controller must be made anew whenever its copy becomes leader: the readings,
// failures and marks it remembers say nothing after another copy has led.
type Controller struct {
	Options
	cached reader // where a step looks first; the API server when nil

	reports map[string]fence.PowerReport
	calls   fence.Calls
	marks   fence.Marks
	gaveUp  bool

	said     map[string]time.Time
	unlisted map[string]bool
	lastStep atomic.Int64
}

func New(o Options) *Controller {
	if o.Now == nil {
		o.Now = time.Now
	}
	c := &Controller{Options: o, reports: map[string]fence.PowerReport{}, marks: fence.Marks{}, said: map[string]time.Time{}, unlisted: map[string]bool{}}
	c.lastStep.Store(o.Now().UnixNano())
	o.Metrics.lead(o.Config)
	return c
}

// Run takes steps until ctx ends or leadership was given up. A value from
// changed makes the next step come early, but no more than one a second.
func (c *Controller) Run(ctx context.Context, changed <-chan struct{}) {
	for {
		again := c.Step(ctx)
		if c.gaveUp {
			return
		}
		if !wait(ctx, nil, time.Second) || !wait(ctx, changed, again-time.Second) {
			return
		}
	}
}

func wait(ctx context.Context, changed <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-changed:
	case <-timer.C:
	}
	return true
}

// Check is the controller's part of /healthz.
func (c *Controller) Check() error {
	if late := c.Now().Sub(time.Unix(0, c.lastStep.Load())); late > stuckAfter {
		return fmt.Errorf("no step for %s", late.Round(time.Second))
	}
	return nil
}

// Step asks once for the next step, does it, and returns when to ask again.
func (c *Controller) Step(ctx context.Context) time.Duration {
	again, err := c.step(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		klog.ErrorS(err, "Step failed; nothing was switched off by it")
		again = afterFailure
		if apierrors.IsConflict(err) {
			again = afterConflict
		}
	}
	c.lastStep.Store(c.Now().UnixNano())
	c.Metrics.step(c.Now())
	if again <= 0 {
		return longestPause
	}
	return min(again, longestPause)
}

func (c *Controller) step(ctx context.Context) (time.Duration, error) {
	var live reader = liveReader{c.Client}
	first := live
	if c.cached != nil {
		first = c.cached
	}
	seen, d, gone, err := c.decide(ctx, first, c.cached == nil)
	if err != nil {
		return 0, err
	}
	// The cache can be behind, also for minutes when its connection hangs. What
	// changes something is therefore decided once more on what the API server
	// says now. So is the end of a cordon or pause, from which a wait is counted.
	if c.cached != nil && (changes(d) || gone) {
		if seen, d, _, err = c.decide(ctx, live, true); err != nil {
			return 0, err
		}
	}
	c.show(seen, d)

	if d.GiveUpLeading {
		c.gaveUp = true
		c.Metrics.stopLeading()
		c.GiveUp(d.Reason)
		return 0, nil
	}
	if d.Action == fence.ActionNothing || d.Action == fence.ActionAlert {
		return d.Again, nil
	}
	if err := c.do(ctx, seen, d); err != nil {
		return 0, err
	}
	if d.Again == 0 {
		return afterAction, nil
	}
	return min(d.Again, afterAction), nil
}

func (c *Controller) decide(ctx context.Context, from reader, live bool) (seen snapshot, d fence.Decision, gone bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	if seen, err = from.read(ctx); err != nil {
		return snapshot{}, fence.Decision{}, false, fmt.Errorf("reading the cluster: %w", err)
	}
	now, nodes := c.Now(), seen.fenceNodes()
	gone = c.marks.Look(nodes, now, live)
	return seen, fence.Decide(fence.Input{
		Now: now, Self: c.Self, Config: c.Config, Nodes: nodes, Power: c.reports, Calls: c.calls, Marks: c.marks,
	}), gone, nil
}

func changes(d fence.Decision) bool {
	switch d.Action {
	case fence.ActionNothing, fence.ActionAlert:
		return false
	case fence.ActionConfirm:
		return len(d.Set)+len(d.Remove) > 0
	}
	return true
}

// do writes the decision to the Node and, only when that succeeded, acts on it.
func (c *Controller) do(ctx context.Context, seen snapshot, d fence.Decision) error {
	ctx, cancel := context.WithTimeout(ctx, c.ActWithin)
	defer cancel()

	if changes(d) {
		if err := c.write(ctx, seen, d); err != nil {
			result := "write-failed"
			if apierrors.IsConflict(err) {
				result = "conflict"
			}
			c.Metrics.acted(d.Action, result)
			return fmt.Errorf("%s on node %s is not done, because it could not be written down: %w", d.Action, d.Node, err)
		}
	}

	server := c.Config.Servers[d.Node]
	switch d.Action {
	case fence.ActionStop:
		began := c.Now()
		err := c.Backend.Stop(ctx, server)
		c.calls.Record(err == nil, c.Now())
		c.Metrics.stopped(err == nil, c.Now().Sub(began))
		if err != nil {
			c.Metrics.acted(d.Action, "failed")
			c.tell(seen, d.Node, corev1.EventTypeWarning, "StopFailed", "The stop of the server failed or its result is unknown: "+err.Error())
			return nil
		}
	case fence.ActionConfirm:
		report := c.Backend.Status(ctx, server)
		c.reports[d.Node] = report
		c.calls.Record(report.State != fence.PowerNoAnswer, c.Now())
		c.Metrics.read(report.State, c.Now().Sub(report.At))
		klog.V(2).InfoS("Read the server's status", "node", d.Node, "instance", server.InstanceID, "status", report.State, "detail", report.Detail)
	}
	if changes(d) {
		c.Metrics.acted(d.Action, "done")
		c.announce(seen, d)
	}
	return nil
}

// write changes the annotations and, together with them, the taint. The
// resource version makes the API server refuse it when anything about the Node
// changed since it was read, and an API server without a majority behind it
// cannot accept it at all.
func (c *Controller) write(ctx context.Context, seen snapshot, d fence.Decision) error {
	node := seen.node(d.Node)
	if node == nil || node.ResourceVersion == "" {
		return errors.New("the node is gone")
	}
	annotations := map[string]any{}
	for key, value := range d.Set {
		annotations[key] = value
	}
	for _, key := range d.Remove {
		annotations[key] = nil
	}
	patch := map[string]any{"metadata": map[string]any{
		"resourceVersion": node.ResourceVersion, "annotations": annotations,
	}}
	// The list of taints is replaced as a whole, which is safe only because of
	// the resource version.
	switch d.Action {
	case fence.ActionTaint:
		patch["spec"] = map[string]any{"taints": append(withoutOurs(node.Spec.Taints), ourTaint)}
	case fence.ActionClearTaint:
		patch["spec"] = map[string]any{"taints": withoutOurs(node.Spec.Taints)}
	}
	body, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = c.Client.CoreV1().Nodes().Patch(ctx, d.Node, types.MergePatchType, body, metav1.PatchOptions{FieldManager: Name})
	return err
}

var ourTaint = corev1.Taint{Key: fence.TaintKey, Value: fence.TaintValue, Effect: fence.TaintEffect}

// withoutOurs leaves a taint with the same key and another value or effect in
// place: somebody else has set it.
func withoutOurs(taints []corev1.Taint) []corev1.Taint {
	kept := []corev1.Taint{}
	for _, t := range taints {
		if t.Key != ourTaint.Key || t.Value != ourTaint.Value || t.Effect != ourTaint.Effect {
			kept = append(kept, t)
		}
	}
	return kept
}

func dashed(s string) string { return strings.ReplaceAll(s, " ", "-") }
