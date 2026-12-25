package controller

import (
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// Name is what events, logs and the API server's audit log call the program.
const Name = "contabo-cloud-controller-manager"

// An unchanged refusal or alert is told again after this. Kubernetes forgets
// events after an hour.
const repeatAfter = 30 * time.Minute

var actionEvents = map[fence.Action]string{
	fence.ActionRecordIntent: "FenceOpened",
	fence.ActionStop:         "ServerStopped",
	fence.ActionConfirm:      "ServerStatusRead",
	fence.ActionTaint:        "NodeOutOfService",
	fence.ActionClearTaint:   "NodeBackInService",
	fence.ActionClose:        "FenceClosed",
}

var alertEvents = map[fence.AlertKind]string{
	fence.AlertConfig:       "FenceConfigUnusable",
	fence.AlertRecord:       "FenceRecordDamaged",
	fence.AlertPowerBackend: "ContaboFails",
	fence.AlertPowerStatus:  "ServerStatusUnclear",
	fence.AlertNotStopping:  "ServerNotStopping",
	fence.AlertHeld:         "FenceHeld",
	fence.AlertCooldown:     "FenceCooldown",
	fence.AlertReturn:       "NodeReturnUnproven",
	fence.AlertTaintStays:   "NodeStaysOutOfService",
}

// announce tells of an action that was done; each one is told.
func (c *Controller) announce(seen snapshot, d fence.Decision) {
	text := d.Reason
	switch d.Action {
	case fence.ActionStop:
		text = "Contabo accepted the stop of the server: " + d.Reason
	case fence.ActionTaint:
		text = "Its pods and volumes are released: " + d.Reason
	}
	c.tell(seen, d.Node, corev1.EventTypeNormal, actionEvents[d.Action], text)
}

// show brings a decision to where a person can see it: metrics always, logs and
// events when it is news.
func (c *Controller) show(seen snapshot, d fence.Decision) {
	now := c.Now()
	phases := map[string]fence.Phase{}
	for name := range c.Config.Servers {
		phases[name] = fence.PhaseNone
	}
	for _, n := range seen.fenceNodes() {
		if _, listed := phases[n.Name]; listed {
			phases[n.Name] = fence.PhaseOf(n, now)
		} else if !c.unlisted[n.Name] {
			c.unlisted[n.Name] = true
			klog.InfoS("The node is not in the configuration: its server is never switched off and it does not count for the majority", "node", n.Name)
		}
	}
	c.Metrics.see(phases, d, now)

	for _, a := range d.Alerts {
		c.tellOnce(seen, a.Node, corev1.EventTypeWarning, alertEvents[a.Kind], a.Text)
	}
	switch {
	case d.Would != "":
		c.tellOnce(seen, d.Node, corev1.EventTypeNormal, "FenceDryRun", d.Reason)
	case d.Action == fence.ActionNothing && d.Node != "" && phases[d.Node] == fence.PhaseNone:
		c.tellOnce(seen, d.Node, corev1.EventTypeNormal, "NotFenced", d.Reason)
	case d.Action == fence.ActionNothing && d.Node != "":
		c.tellOnce(seen, d.Node, corev1.EventTypeNormal, "FenceWaiting", d.Reason)
	}
}

// numbers also matches times such as 59s and 1h2m3s, which gain letters as they
// grow.
var numbers = regexp.MustCompile(`[0-9]+(h|ms|m|s)?`)

// tellOnce leaves out what was said a short while ago. Texts that differ in
// their numbers only are the same: most count the time that has passed.
func (c *Controller) tellOnce(seen snapshot, node, kind, reason, text string) {
	now := c.Now()
	for key, at := range c.said {
		if now.Sub(at) >= repeatAfter {
			delete(c.said, key)
		}
	}
	key := node + "\n" + reason + "\n" + numbers.ReplaceAllString(text, "")
	if _, before := c.said[key]; before {
		return
	}
	c.said[key] = now
	c.tell(seen, node, kind, reason, text)
}

func (c *Controller) tell(seen snapshot, node, kind, reason, text string) {
	if kind == corev1.EventTypeWarning {
		klog.InfoS("Needs attention", "node", node, "reason", reason, "text", text)
	} else {
		klog.InfoS("Lost nodes", "node", node, "reason", reason, "text", text)
	}
	object := seen.node(node)
	if object == nil {
		return
	}
	c.Events.Event(&corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: object.Name, UID: object.UID}, kind, reason, text)
}
