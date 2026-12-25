package fence

import (
	"fmt"
	"slices"
	"strconv"
	"time"
)

// AnnotationPrefix begins every annotation of this controller, a person's and
// its own.
const AnnotationPrefix = "contabo-ccm.ezintz.github.io/"

// AnnotationPauseUntil is set by a person, to a time such as
// 2026-12-31T18:00:00Z. Until then the node is left alone.
const AnnotationPauseUntil = AnnotationPrefix + "pause-until"

// The record of a fence. It is on the Node so that another copy of the
// controller can go on where one stopped, also when the first one ran on the
// lost node.
//
// A kubelet can edit the annotations of its own Node. The record is therefore
// never proof that a server is off: the taint also needs a reading that this
// copy of the controller made itself, and which server is stopped comes from
// the configuration.
const (
	annotationStarted   = AnnotationPrefix + "fence-started"
	annotationInstance  = AnnotationPrefix + "fence-instance"
	annotationBootID    = AnnotationPrefix + "fence-boot-id"
	annotationFirstStop = AnnotationPrefix + "fence-first-stop"
	annotationLastStop  = AnnotationPrefix + "fence-last-stop"
	annotationStopped   = AnnotationPrefix + "fence-stopped-seen"
	annotationTainted   = AnnotationPrefix + "fence-tainted"

	// The only one that stays when a fence is over.
	annotationEnded = AnnotationPrefix + "fence-ended"
)

var openAnnotations = []string{
	annotationStarted, annotationInstance, annotationBootID, annotationFirstStop,
	annotationLastStop, annotationStopped, annotationTainted,
}

type record struct {
	instance  int64
	bootID    string
	started   time.Time
	firstStop time.Time
	lastStop  time.Time // written before the stop is sent, so it may not have been
	stopped   time.Time // first reading of "stopped" since the last stop
	tainted   time.Time
}

// Phase is how far the fence recorded on a node has got.
type Phase string

const (
	PhaseNone         Phase = "none"
	PhaseOpened       Phase = "opened"         // nothing was stopped yet
	PhaseStopping     Phase = "stopping"       // a stop was sent, or was about to be
	PhaseStoppedSeen  Phase = "stopped-seen"   // reported as stopped once
	PhaseOutOfService Phase = "out-of-service" // the taint was set
	PhaseDamaged      Phase = "damaged"        // the record cannot be read
)

// Phases has every phase, in the order a fence goes through them.
var Phases = []Phase{PhaseNone, PhaseOpened, PhaseStopping, PhaseStoppedSeen, PhaseOutOfService, PhaseDamaged}

// PhaseOf is for showing a person where a fence is. Decide does not use it.
func PhaseOf(n Node, now time.Time) Phase {
	if !hasOpenFence(n) {
		return PhaseNone
	}
	r, err := readRecord(n, now)
	switch {
	case err != nil:
		return PhaseDamaged
	case !r.tainted.IsZero():
		return PhaseOutOfService
	case !r.stopped.IsZero():
		return PhaseStoppedSeen
	case !r.lastStop.IsZero():
		return PhaseStopping
	}
	return PhaseOpened
}

func hasOpenFence(n Node) bool {
	return slices.ContainsFunc(openAnnotations, func(key string) bool {
		_, there := n.Annotations[key]
		return there
	})
}

func readRecord(n Node, now time.Time) (record, error) {
	var r record
	for _, f := range []struct {
		key    string
		into   *time.Time
		needed bool
	}{
		{annotationStarted, &r.started, true},
		{annotationFirstStop, &r.firstStop, false},
		{annotationLastStop, &r.lastStop, false},
		{annotationStopped, &r.stopped, false},
		{annotationTainted, &r.tainted, false},
	} {
		at, there, err := readTime(n, f.key, now)
		if err != nil {
			return r, err
		}
		if f.needed && !there {
			return r, fmt.Errorf("%s is missing", f.key)
		}
		*f.into = at
	}
	laterStep := !r.stopped.IsZero() || !r.tainted.IsZero()
	if r.firstStop.IsZero() != r.lastStop.IsZero() || (r.lastStop.IsZero() && laterStep) {
		return r, fmt.Errorf("the steps recorded do not follow from each other")
	}
	id, err := strconv.ParseInt(n.Annotations[annotationInstance], 10, 64)
	if err != nil {
		return r, fmt.Errorf("%s is not a server id", annotationInstance)
	}
	r.instance = id
	if r.bootID = n.Annotations[annotationBootID]; r.bootID == "" {
		return r, fmt.Errorf("%s is missing", annotationBootID)
	}
	return r, nil
}

// readTime reads a time this controller wrote. One in the future was not
// written by it, or by a copy whose clock is wrong; waits counted from it could
// last forever.
func readTime(n Node, key string, now time.Time) (at time.Time, there bool, err error) {
	text, there := n.Annotations[key]
	if !there {
		return time.Time{}, false, nil
	}
	at, err = time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, true, fmt.Errorf("%s is not a time", key)
	}
	if at.After(now.Add(time.Minute)) {
		return time.Time{}, true, fmt.Errorf("%s is in the future", key)
	}
	return at, true, nil
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
