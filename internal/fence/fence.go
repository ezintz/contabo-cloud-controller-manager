// Package fence decides when a lost Kubernetes node is switched off and its pods
// are released, and when it is taken back. It is only the decision: it calls
// nobody, knows no Kubernetes client and gets the time as a value. Whoever
// calls it reads the cluster, asks for the next step, does it and asks again.
//
// Why a node has to be off first: Kubernetes cannot tell a dead node from one
// that is merely cut off. A pod on a cut-off node may still be writing to its
// volume, so a second copy elsewhere would damage the data. Only the taint
// node.kubernetes.io/out-of-service releases pods and volumes, and Kubernetes
// believes it without checking. It must therefore never be set on a node that
// could still be running.
//
// Where the situation is unclear, the answer is always the one that switches
// nothing off and sets no taint.
package fence

import (
	"fmt"
	"net/netip"
	"time"
)

// The taint Kubernetes releases pods and volumes on.
const (
	TaintKey    = "node.kubernetes.io/out-of-service"
	TaintValue  = "nodeshutdown"
	TaintEffect = "NoExecute"
)

// Ready is the status of a node's Ready condition. Unknown means the kubelet
// has stopped reporting. False comes from a kubelet that still runs, so a node
// with it is not lost.
type Ready string

const (
	ReadyTrue    Ready = "True"
	ReadyFalse   Ready = "False"
	ReadyUnknown Ready = "Unknown"
)

type Node struct {
	Name       string
	Ready      Ready
	ReadySince time.Time // the condition's lastTransitionTime
	Cordoned   bool      // spec.unschedulable
	BootID     string    // status.nodeInfo.bootID

	// Annotations hold a person's pause and the record of a fence.
	Annotations map[string]string

	// OutOfService is whether the taint with TaintKey is set, whatever its
	// value and effect.
	OutOfService bool

	// TerminatingPod is whether a pod with a volume claim on the node has been
	// told to end and has not. VolumeAttachment is whether a volume is still
	// attached to the node.
	TerminatingPod   bool
	VolumeAttachment bool
}

// Server is the server behind a node. The configuration names it and never the
// Node object: a kubelet can edit its own Node, and one that was broken into
// could point the controller at another server.
type Server struct {
	InstanceID int64
	Address    netip.Addr // the public address Contabo must report for that id
}

type Config struct {
	// Enforce lets the controller act. Without it, which is the default, every
	// decision only says what would be done.
	Enforce bool

	// Servers has every node of the cluster by name. Majority is counted over
	// this list, so a node missing from the cluster counts as lost.
	Servers map[string]Server

	Timing Timing
}

// Timing holds the waits; one that is zero gets its default.
type Timing struct {
	Delay         time.Duration // how long a node must be lost, 10 minutes
	ConfirmGap    time.Duration // between the two readings of "stopped", 15 seconds
	RepeatStop    time.Duration // between two stops of a server that keeps running, 1 minute
	StopAlert     time.Duration // from the first stop until a person is told, 5 minutes
	ReturnReady   time.Duration // how long a returned node must be Ready, 2 minutes
	TaintAlert    time.Duration // how long a taint may stay before a person is told, 1 hour
	Cooldown      time.Duration // from the end of a fence to the next one anywhere, 1 hour
	ResumeDelay   time.Duration // from the end of a cordon or pause until a node that is still lost may be fenced, 5 minutes
	GiveUpLeading int           // failed calls in a row until another copy is to try, 5
}

const (
	// A status older than this is read again before anything rests on it.
	freshFor = time.Minute
	// Two readings of "stopped" further apart than this do not belong together.
	confirmWindow = 5 * time.Minute
	// How soon to look again while something is going on.
	poll = 15 * time.Second
	// Pause after the first failed call; it doubles up to longestBackoff.
	firstBackoff   = 15 * time.Second
	longestBackoff = 2 * time.Minute
)

func (t Timing) withDefaults() Timing {
	for _, f := range []struct {
		value *time.Duration
		def   time.Duration
	}{
		{&t.Delay, 10 * time.Minute},
		{&t.ConfirmGap, 15 * time.Second},
		{&t.RepeatStop, time.Minute},
		{&t.StopAlert, 5 * time.Minute},
		{&t.ReturnReady, 2 * time.Minute},
		{&t.TaintAlert, time.Hour},
		{&t.Cooldown, time.Hour},
		{&t.ResumeDelay, 5 * time.Minute},
	} {
		if *f.value == 0 {
			*f.value = f.def
		}
	}
	if t.GiveUpLeading == 0 {
		t.GiveUpLeading = 5
	}
	return t
}

// Validate finds a configuration that could switch off the wrong server or
// never finish. Decide refuses to act on one.
func (c Config) Validate() error {
	byID, byAddress := map[int64]string{}, map[netip.Addr]string{}
	for name, server := range c.Servers {
		if name == "" {
			return fmt.Errorf("a server has no node name")
		}
		if server.InstanceID <= 0 {
			return fmt.Errorf("node %s: %d is not a server id", name, server.InstanceID)
		}
		if !server.Address.IsValid() || server.Address.IsUnspecified() {
			return fmt.Errorf("node %s has no valid address", name)
		}
		address := server.Address.Unmap()
		if other, taken := byID[server.InstanceID]; taken {
			return fmt.Errorf("nodes %s and %s have the same server id %d", min(name, other), max(name, other), server.InstanceID)
		}
		if other, taken := byAddress[address]; taken {
			return fmt.Errorf("nodes %s and %s have the same address %s", min(name, other), max(name, other), address)
		}
		byID[server.InstanceID], byAddress[address] = name, name
	}
	t := c.Timing.withDefaults()
	for _, d := range []time.Duration{t.Delay, t.ConfirmGap, t.RepeatStop, t.StopAlert, t.ReturnReady, t.TaintAlert, t.Cooldown, t.ResumeDelay, time.Duration(t.GiveUpLeading)} {
		if d < 0 {
			return fmt.Errorf("a wait is negative")
		}
	}
	if t.ConfirmGap >= confirmWindow {
		return fmt.Errorf("the gap between two readings must be shorter than %s", confirmWindow)
	}
	return nil
}

// PowerState is what one reading of a server's status proved.
type PowerState string

const (
	// PowerStopped is a complete answer with status "stopped" for the expected
	// id and address, and nothing less.
	PowerStopped PowerState = "stopped"
	PowerRunning PowerState = "running"
	// PowerOther is any other status, or an answer that contradicts itself.
	PowerOther PowerState = "other"
	// PowerWrongServer is an answer about a server with another id or address.
	PowerWrongServer PowerState = "wrong server"
	PowerNotFound    PowerState = "not found"
	// PowerNoAnswer is a call that failed, was refused or took too long.
	PowerNoAnswer PowerState = "no answer"
)

// PowerReport is one reading of a server's status. The zero value means that
// nothing has been read yet.
type PowerReport struct {
	// At is when the reading began. A slow answer describes the server at an
	// unknown moment after that, so only the beginning proves that a reading
	// came after a stop.
	At     time.Time
	State  PowerState
	Detail string // for a person: what was answered

	// Refused tells apart a call that was turned down, because of the login or
	// its rights, from one that failed. No decision rests on it.
	Refused bool
}

// Calls counts failed calls to the power backend in a row. It lives in memory
// only, so that another copy that takes over starts with a clean count.
type Calls struct {
	Failures    int
	LastFailure time.Time
}

// Record notes how a call ended.
func (c *Calls) Record(ok bool, now time.Time) {
	if ok {
		*c = Calls{}
		return
	}
	c.Failures++
	c.LastFailure = now
}

func (c Calls) pause() time.Duration {
	d := firstBackoff << min(c.Failures-1, 10)
	return min(d, longestBackoff)
}

// Mark is what a copy of the controller remembers about the cordon or pause of a
// node.
type Mark struct {
	On     bool      // there at the last look
	Lifted time.Time // when it was first found gone
}

// Marks has the marks by node. Nothing on a Node says when it was uncordoned, so
// that is known only to a copy that saw the cordon. It lives in memory only: a
// copy that takes over knows of no mark that ended before.
type Marks map[string]Mark

// Look has to be called with every reading of the nodes, before the decision
// that is made from it. A reading that may be out of date can show a mark, but
// not that one has ended: then gone is true, and the nodes have to be read live.
func (m Marks) Look(nodes []Node, now time.Time, live bool) (gone bool) {
	for _, n := range nodes {
		if end, there, err := pause(n); n.Cordoned || there && (err != nil || now.Before(end)) {
			m[n.Name] = Mark{On: true}
			continue
		}
		if m[n.Name].On {
			gone = true
			if live {
				m[n.Name] = Mark{Lifted: now}
			}
		}
	}
	return gone
}

// pause is until when a person has paused the node, also if that is over.
func pause(n Node) (end time.Time, there bool, err error) {
	text, there := n.Annotations[AnnotationPauseUntil]
	if !there {
		return time.Time{}, false, nil
	}
	end, err = time.Parse(time.RFC3339, text)
	return end, true, err
}

type Input struct {
	Now    time.Time
	Self   string // the node this copy of the controller runs on
	Config Config
	Nodes  []Node

	// Power is the latest reading per node by this copy of the controller.
	Power map[string]PowerReport
	Calls Calls
	Marks Marks
}

type Action string

const (
	// ActionNothing: Reason says why.
	ActionNothing Action = "nothing"
	// ActionAlert: nothing to do but tell a person; see Decision.Alerts.
	ActionAlert Action = "alert"
	// ActionRecordIntent opens a fence. It consists of the writes only.
	ActionRecordIntent Action = "record intent"
	// ActionStop: cut the server's power.
	ActionStop Action = "stop"
	// ActionConfirm: read the server's status. Before a stop this shows that
	// the id belongs to the right server, after it that the server is off.
	ActionConfirm Action = "confirm"
	// ActionTaint: set the taint, in the same write as the annotations.
	ActionTaint Action = "taint"
	// ActionClearTaint: remove the taint, in the same write as the annotations.
	ActionClearTaint Action = "clear taint"
	// ActionClose ends a fence that never set a taint. It consists of the
	// writes only.
	ActionClose Action = "close"
)

type AlertKind string

const (
	AlertConfig       AlertKind = "config"        // the configuration cannot be used
	AlertRecord       AlertKind = "record"        // the annotations are damaged or contradict each other
	AlertPowerBackend AlertKind = "power-backend" // Contabo fails or refuses
	AlertPowerStatus  AlertKind = "power-status"  // Contabo's answer makes no sense or names another server
	AlertNotStopping  AlertKind = "not-stopping"  // stopped long ago and still not off
	AlertHeld         AlertKind = "held"          // a half-done fence may not go on
	AlertCooldown     AlertKind = "cooldown"      // a node is lost again soon after a fence
	AlertReturn       AlertKind = "return"        // the node is back, but not proven to be a fresh start
	AlertTaintStays   AlertKind = "taint-stays"   // the taint has been set for long
)

type Alert struct {
	Kind AlertKind
	Node string
	Text string
}

// Refusal is why the fence of a lost node does not begin although the node has
// been silent for long enough and a pod with a volume is stuck on it. A reason
// that is also an alert has the name of its AlertKind.
type Refusal string

const (
	RefusalDryRun        Refusal = "dry-run"
	RefusalNotConfigured Refusal = "not-configured"
	RefusalOwnNode       Refusal = "own-node" // this copy of the controller runs on it
	RefusalCordoned      Refusal = "cordoned"
	RefusalPaused        Refusal = "paused"
	RefusalForeignTaint  Refusal = "foreign-taint" // somebody else has taken a node out of service
	RefusalTooFewReady   Refusal = "too-few-ready"
	RefusalOtherFence    Refusal = "other-fence"  // one fence at a time
	RefusalResumeDelay   Refusal = "resume-delay" // its cordon or pause ended a short while ago
)

// Decision is the next step.
//
// Set and Remove are changes to the node's annotations. They are written
// before the action is done, in one update that fails when the Node changed
// since it was read, and when that write fails the action must not be done.
// This is what keeps a cut-off controller from switching anything off: the
// write only succeeds where a majority of the control plane agrees.
type Decision struct {
	Action Action
	Node   string
	Reason string
	Set    map[string]string
	Remove []string

	Alerts []Alert

	// Refused has every lost node that should be fenced by now and is not, not
	// only the one this step is about.
	Refused map[string]Refusal

	// Would is, in a dry run, the action that was held back.
	Would Action

	// GiveUpLeading asks this copy to let another one lead: Contabo may be
	// reachable from there.
	GiveUpLeading bool

	// Again is how soon to ask again even if nothing in the cluster changes;
	// zero means only when something does.
	Again time.Duration
}

// Decide names the next step. Asked twice with the same input it gives the same
// answer.
func Decide(in Input) Decision {
	d := decide(in)
	if !in.Config.Enforce {
		d = d.dryRun()
	}
	if d.Action == ActionNothing && len(d.Alerts) > 0 {
		d.Action = ActionAlert
	}
	d.Refused = refusals(in)
	return d
}

// dryRun takes everything out of a decision that would change something. What
// remains is reading a server's status, which shows whether the configured ids
// are right.
func (d Decision) dryRun() Decision {
	writes := len(d.Set)+len(d.Remove) > 0
	d.GiveUpLeading = false
	switch d.Action {
	case ActionNothing, ActionAlert:
		return d
	case ActionConfirm:
		if !writes {
			return d
		}
	}
	d.Would, d.Action = d.Action, ActionNothing
	d.Reason = fmt.Sprintf("dry run, would do %q: %s", d.Would, d.Reason)
	d.Set, d.Remove = nil, nil
	return d
}
