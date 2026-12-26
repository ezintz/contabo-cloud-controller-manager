package fence

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func decide(in Input) Decision {
	if err := in.Config.Validate(); err != nil {
		return Decision{Action: ActionNothing, Reason: "the configuration cannot be used",
			Alerts: []Alert{{Kind: AlertConfig, Text: err.Error()}}}
	}
	if in.Self == "" {
		return Decision{Action: ActionNothing, Reason: "it is not known which node this copy runs on",
			Alerts: []Alert{{Kind: AlertConfig, Text: "the name of the controller's own node is not set"}}}
	}
	s := situation{Input: in, t: in.Config.Timing.withDefaults()}

	var open []string
	for _, n := range in.Nodes {
		if hasOpenFence(n) {
			open = append(open, n.Name)
		}
	}
	switch len(open) {
	case 0:
		return s.withoutFence()
	case 1:
		i := slices.IndexFunc(in.Nodes, func(n Node) bool { return n.Name == open[0] })
		return s.goOn(in.Nodes[i])
	}
	slices.Sort(open)
	return Decision{Action: ActionNothing, Reason: "more than one fence is open", Again: poll,
		Alerts: []Alert{{Kind: AlertRecord, Node: open[0], Text: "fences are recorded on several nodes at once: " + strings.Join(open, ", ")}}}
}

type situation struct {
	Input
	t Timing
}

func (s situation) age(at time.Time) time.Duration { return s.Now.Sub(at) }

// inStateFor is how long the Ready condition has been what it is; zero when
// that is not known, so that nothing is ever due because of a missing time.
func (s situation) inStateFor(n Node) time.Duration {
	if n.ReadySince.IsZero() {
		return 0
	}
	return s.age(n.ReadySince)
}

// withoutFence runs while no fence is open.
func (s situation) withoutFence() Decision {
	var lost []Node
	for _, n := range s.Nodes {
		if n.Ready == ReadyUnknown {
			lost = append(lost, n)
		}
	}
	if len(lost) == 0 {
		return Decision{Action: ActionNothing, Reason: "no node is lost"}
	}
	slices.SortFunc(lost, func(a, b Node) int {
		if c := a.ReadySince.Compare(b.ReadySince); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})

	var reasons []string
	var alerts []Alert
	for _, n := range lost {
		if o := s.obstacle(n); o != nil {
			reasons = append(reasons, "node "+n.Name+": "+o.reason)
			alerts = append(alerts, o.alerts(n)...)
			continue
		}
		if o := s.resuming(n); o != nil {
			reasons = append(reasons, "node "+n.Name+": "+o.reason)
			continue
		}
		report, next := s.read(n, time.Time{})
		if next != nil {
			next.Alerts = append(alerts, next.Alerts...)
			return *next
		}
		if a := unusable(n, report); a != nil {
			reasons = append(reasons, "node "+n.Name+": "+a.Text)
			alerts = append(alerts, *a)
			continue
		}
		return Decision{Action: ActionRecordIntent, Node: n.Name, Alerts: alerts, Again: poll,
			Reason: fmt.Sprintf("lost for %s with a pod and a volume stuck on it; Contabo reports its server %d as %s",
				s.inStateFor(n).Round(time.Second), s.Config.Servers[n.Name].InstanceID, report.State),
			Set: map[string]string{
				annotationStarted:  stamp(s.Now),
				annotationInstance: strconv.FormatInt(s.Config.Servers[n.Name].InstanceID, 10),
				annotationBootID:   n.BootID,
			}}
	}
	return Decision{Action: ActionNothing, Node: lost[0].Name, Reason: strings.Join(reasons, "; "), Alerts: alerts, Again: poll}
}

// refusals names, for every lost node whose fence would be due and has not
// begun, what holds it back. It looks at each node by itself, because a decision
// is about one node only: while a fence is open it never gets to the others.
func refusals(in Input) map[string]Refusal {
	if in.Config.Validate() != nil || in.Self == "" {
		return nil
	}
	s := situation{Input: in, t: in.Config.Timing.withDefaults()}
	found := map[string]Refusal{}
	for _, n := range in.Nodes {
		if hasOpenFence(n) || n.Ready != ReadyUnknown || s.inStateFor(n) < s.t.Delay || !n.TerminatingPod || !n.VolumeAttachment {
			continue
		}
		if r := s.refusal(n); r != "" {
			found[n.Name] = r
		}
	}
	return found
}

func (s situation) refusal(n Node) Refusal {
	// Before the conditions: in a dry run, lifting a cordon would change nothing.
	if !s.Config.Enforce {
		return RefusalDryRun
	}
	if o := s.standstill(n); o != nil {
		return o.refusal
	}
	if slices.ContainsFunc(s.Nodes, hasOpenFence) {
		return RefusalOtherFence
	}
	if o := s.obstacle(n); o != nil {
		return o.refusal
	}
	if o := s.resuming(n); o != nil {
		return o.refusal
	}
	if report := s.Power[n.Name]; report.State != "" {
		if a := unusable(n, report); a != nil {
			return Refusal(a.Kind)
		}
	}
	return ""
}

// goOn continues the one open fence from what its node's annotations say.
func (s situation) goOn(n Node) Decision {
	r, err := readRecord(n, s.Now)
	if err != nil {
		return s.stay(n, "the record of the fence is damaged", &Alert{AlertRecord, n.Name, err.Error()})
	}
	switch {
	case !r.tainted.IsZero() && !n.OutOfService:
		return s.close(n, "somebody removed the taint", true)
	case n.OutOfService && r.tainted.IsZero():
		return s.stay(n, "somebody else set the taint", &Alert{AlertRecord, n.Name,
			"the taint " + TaintKey + " was set during the fence, but not by this controller, which will not remove it"})
	case !r.tainted.IsZero():
		return s.waitForReturn(n, r)
	case r.lastStop.IsZero():
		return s.beforeStop(n, r)
	default:
		return s.afterStop(n, r)
	}
}

// beforeStop checks everything once more. As long as no stop was sent, a fence
// that is no longer justified is simply dropped.
func (s situation) beforeStop(n Node, r record) Decision {
	if o := s.obstacle(n); o != nil {
		d := s.close(n, "dropped before the server was stopped: "+o.reason, false)
		d.Alerts = o.alerts(n)
		return d
	}
	// The mark may have come and gone while nobody led or nothing could be written.
	if o := s.resuming(n); o != nil {
		return s.close(n, "dropped before the server was stopped: "+o.reason, false)
	}
	if o := s.otherServer(n, r); o != nil {
		return s.close(n, "dropped before the server was stopped: "+o.reason, false)
	}
	report, next := s.read(n, time.Time{})
	if next != nil {
		return *next
	}
	if a := unusable(n, report); a != nil {
		d := s.close(n, "dropped before the server was stopped: "+a.Text, false)
		d.Alerts = []Alert{*a}
		return d
	}
	return s.stop(n, r, "the intent is recorded")
}

func (s situation) stop(n Node, r record, reason string) Decision {
	set := map[string]string{annotationLastStop: stamp(s.Now)}
	if r.firstStop.IsZero() {
		set[annotationFirstStop] = stamp(s.Now)
	}
	return Decision{Action: ActionStop, Node: n.Name, Reason: reason, Set: set, Remove: []string{annotationStopped}, Again: poll}
}

// afterStop looks for proof that the server is off. A stop may have been sent
// or may still be on its way, so the fence stays open until the server is
// known to be off or the node is known to be back.
func (s situation) afterStop(n Node, r record) Decision {
	switch n.Ready {
	case ReadyTrue:
		if s.inStateFor(n) < s.t.ReturnReady {
			return s.stay(n, "the node reports again although no taint was set; waiting whether that lasts", nil)
		}
		report, next := s.read(n, r.lastStop)
		if next != nil {
			return *next
		}
		if report.State != PowerRunning {
			return s.stay(n, "the node reports, but its server is not said to run", &Alert{AlertReturn, n.Name,
				"the node is Ready although Contabo's answer is: " + describe(report)})
		}
		return s.close(n, "the node is back and no taint was set", true)
	case ReadyUnknown:
	default:
		return s.stay(n, "the node's kubelet reports, so its server is not off", &Alert{AlertHeld, n.Name,
			"the server was stopped, but the node reports that it is not Ready"})
	}

	for _, o := range []*obstacle{s.otherServer(n, r), s.standstill(n)} {
		if o != nil {
			return s.stay(n, "the fence may not go on: "+o.reason, &Alert{AlertHeld, n.Name,
				"the server was stopped, but its pods are not released: " + o.reason})
		}
	}

	d := s.confirmOff(n, r)
	if d.Action != ActionTaint && s.age(r.firstStop) >= s.t.StopAlert {
		d.Alerts = append(d.Alerts, Alert{AlertNotStopping, n.Name,
			fmt.Sprintf("the server was first stopped %s ago and is still not confirmed to be off", s.age(r.firstStop).Round(time.Second))})
	}
	return d
}

func (s situation) confirmOff(n Node, r record) Decision {
	// A reading counts only if it began after the last stop and after the node
	// last went silent: one from before says nothing about now.
	from := r.lastStop
	if n.ReadySince.After(from) {
		from = n.ReadySince
	}
	report, next := s.read(n, from)
	if next != nil {
		return *next
	}

	if report.State == PowerStopped {
		gap := report.At.Sub(r.stopped)
		switch {
		case !r.stopped.After(from) || gap > confirmWindow:
			return Decision{Action: ActionConfirm, Node: n.Name, Again: s.t.ConfirmGap,
				Reason: "Contabo reports the server as stopped for the first time; it has to do so twice",
				Set:    map[string]string{annotationStopped: stamp(report.At)}}
		case gap >= s.t.ConfirmGap:
			return Decision{Action: ActionTaint, Node: n.Name, Again: poll,
				Reason: fmt.Sprintf("Contabo reported the server as stopped twice, %s apart", gap.Round(time.Second)),
				Set:    map[string]string{annotationTainted: stamp(s.Now)}}
		}
		if wait := s.t.ConfirmGap - s.age(r.stopped); wait > 0 {
			return Decision{Action: ActionNothing, Node: n.Name, Again: wait, Reason: "waiting for the second reading"}
		}
		return s.confirm(n, "second reading")
	}

	if !r.stopped.IsZero() {
		return Decision{Action: ActionConfirm, Node: n.Name, Again: poll, Remove: []string{annotationStopped},
			Reason: "the server is no longer reported as stopped: " + describe(report)}
	}

	reason := "the server is not off yet: " + describe(report)
	var alerts []Alert
	if a := unusable(n, report); a != nil {
		alerts = []Alert{*a}
	} else if s.age(r.lastStop) >= s.t.RepeatStop {
		o := s.obstacle(n)
		if o == nil {
			o = s.resuming(n)
		}
		if o == nil {
			return s.stop(n, r, "the server still runs after the last stop")
		}
		reason += "; it is not stopped again: " + o.reason
	}
	d := Decision{Action: ActionNothing, Node: n.Name, Reason: reason, Again: poll}
	if s.age(report.At) >= poll {
		d = s.confirm(n, reason)
	}
	d.Alerts = alerts
	return d
}

// waitForReturn runs while the taint is set.
func (s situation) waitForReturn(n Node, r record) Decision {
	d := s.returned(n, r)
	if d.Action != ActionClearTaint && s.age(r.tainted) >= s.t.TaintAlert {
		d.Alerts = append(d.Alerts, Alert{AlertTaintStays, n.Name,
			fmt.Sprintf("the node has been out of service for %s", s.age(r.tainted).Round(time.Second))})
	}
	return d
}

func (s situation) returned(n Node, r record) Decision {
	if n.Ready != ReadyTrue {
		return s.stay(n, "the node is out of service; somebody has to start its server", nil)
	}
	if s.inStateFor(n) < s.t.ReturnReady {
		return s.stay(n, "the node reports again; waiting whether that lasts", nil)
	}
	kept := func(why string) Decision {
		return s.stay(n, "the taint stays: "+why, &Alert{AlertReturn, n.Name, "the node is Ready, but the taint stays: " + why})
	}
	// The same boot id means that the machine never went down, so whatever its
	// pods were writing may still be going on.
	if n.BootID == "" || n.BootID == r.bootID {
		return kept("its boot id does not show that it was started anew")
	}
	if o := s.otherServer(n, r); o != nil {
		return kept(o.reason)
	}
	report, next := s.read(n, r.tainted)
	if next != nil {
		return *next
	}
	if report.State != PowerRunning {
		return kept("Contabo's answer about its server is: " + describe(report))
	}
	return Decision{Action: ActionClearTaint, Node: n.Name, Again: poll,
		Reason: "the server was started anew and the node has been Ready for " + s.inStateFor(n).Round(time.Second).String(),
		Set:    map[string]string{annotationEnded: stamp(s.Now)}, Remove: openAnnotations}
}

// read returns the latest reading of the server's status if it began after
// from and is fresh, or else the step that leads to one.
func (s situation) read(n Node, from time.Time) (PowerReport, *Decision) {
	report := s.Power[n.Name]
	var alerts []Alert
	if s.Calls.Failures > 0 {
		alerts = append(alerts, Alert{AlertPowerBackend, n.Name,
			fmt.Sprintf("%d calls to Contabo in a row failed; last answer: %s", s.Calls.Failures, describe(report))})
		// A dry run keeps leading, so it has to go on asking: nothing else
		// would ever reset the count.
		if s.Config.Enforce && s.Calls.Failures >= s.t.GiveUpLeading {
			return report, &Decision{Action: ActionNothing, Node: n.Name, Alerts: alerts, GiveUpLeading: true, Again: poll,
				Reason: "Contabo cannot be reached from here; another copy should try"}
		}
		if wait := s.Calls.pause() - s.age(s.Calls.LastFailure); wait > 0 {
			return report, &Decision{Action: ActionNothing, Node: n.Name, Alerts: alerts, Again: wait,
				Reason: "waiting before Contabo is asked again"}
		}
	}
	if report.State == "" || report.State == PowerNoAnswer || !report.At.After(from) || s.age(report.At) > freshFor {
		d := s.confirm(n, "the server's status has to be read")
		if a := unusable(n, report); a != nil && report.State != "" && len(alerts) == 0 {
			alerts = append(alerts, *a)
		}
		d.Alerts = alerts
		return report, &d
	}
	return report, nil
}

func (s situation) confirm(n Node, reason string) Decision {
	return Decision{Action: ActionConfirm, Node: n.Name, Reason: reason, Again: poll}
}

// stay keeps an open fence as it is.
func (s situation) stay(n Node, reason string, alert *Alert) Decision {
	d := Decision{Action: ActionNothing, Node: n.Name, Reason: reason, Again: poll}
	if alert != nil {
		d.Alerts = []Alert{*alert}
	}
	return d
}

// close ends a fence that has no taint. After a stop the cooldown starts.
func (s situation) close(n Node, reason string, stopped bool) Decision {
	d := Decision{Action: ActionClose, Node: n.Name, Reason: reason, Remove: openAnnotations, Again: poll}
	if stopped {
		d.Set = map[string]string{annotationEnded: stamp(s.Now)}
	}
	return d
}

func describe(r PowerReport) string {
	switch {
	case r.State == "":
		return "none yet"
	case r.Detail == "":
		return string(r.State)
	}
	return string(r.State) + " (" + r.Detail + ")"
}

// unusable returns the alert for a reading that neither says running nor
// stopped. Such a server is not touched: nobody knows what is going on there.
func unusable(n Node, r PowerReport) *Alert {
	switch r.State {
	case PowerRunning, PowerStopped:
		return nil
	case PowerNoAnswer:
		return &Alert{AlertPowerBackend, n.Name, "Contabo gives no usable answer: " + describe(r)}
	}
	return &Alert{AlertPowerStatus, n.Name, "Contabo's answer about the server is: " + describe(r)}
}

// An obstacle is why a node must not be touched, and whether a person has to
// hear of it.
type obstacle struct {
	reason  string
	refusal Refusal // empty when waiting is all it takes
	alert   AlertKind
}

func (o obstacle) alerts(n Node) []Alert {
	if o.alert == "" {
		return nil
	}
	return []Alert{{o.alert, n.Name, o.reason}}
}

// obstacle names the first condition for switching a server off that does not
// hold, or nil when all do. That no other fence is open is not among them:
// decide looks at an open fence before anything else.
func (s situation) obstacle(n Node) *obstacle {
	if o := s.standstill(n); o != nil {
		return o
	}
	if n.Ready != ReadyUnknown {
		return &obstacle{reason: "it is not lost"}
	}
	if lost := s.inStateFor(n); lost < s.t.Delay {
		return &obstacle{reason: fmt.Sprintf("lost for %s, which is less than %s", lost.Round(time.Second), s.t.Delay)}
	}
	if !n.TerminatingPod || !n.VolumeAttachment {
		return &obstacle{reason: "no pod with a volume is stuck on it"}
	}
	for _, other := range s.Nodes {
		ended, there, err := readTime(other, annotationEnded, s.Now)
		if err != nil {
			return &obstacle{reason: "when the last fence on node " + other.Name + " ended cannot be read: " + err.Error(), refusal: Refusal(AlertRecord), alert: AlertRecord}
		}
		if there && s.age(ended) < s.t.Cooldown {
			return &obstacle{reason: fmt.Sprintf("the last fence, on node %s, ended %s ago, which is less than %s",
				other.Name, s.age(ended).Round(time.Second), s.t.Cooldown), refusal: Refusal(AlertCooldown), alert: AlertCooldown}
		}
	}
	if n.BootID == "" {
		return &obstacle{reason: "its boot id is not known, so its return could not be recognised", refusal: Refusal(AlertRecord), alert: AlertRecord}
	}
	return nil
}

// resuming is an obstacle for a while after the cordon or pause of a lost node
// ended: whoever ended it may have done so while the server still starts, and
// the node was silent for long because of their work. It has to be asked before
// every stop, also a repeated one. It is no part of obstacle, so that it cannot
// get into the way of the taint for a server that is off.
func (s situation) resuming(n Node) *obstacle {
	lifted := s.Marks[n.Name].Lifted
	// The end of a pause that ran out is still on the Node, so a copy that has
	// just taken over knows it as well.
	if end, there, err := pause(n); there && err == nil && end.After(lifted) && !end.After(s.Now) {
		lifted = end
	}
	// Before the node went silent it was back, so the work was over.
	if lifted.IsZero() || lifted.Before(n.ReadySince) || s.age(lifted) >= s.t.ResumeDelay {
		return nil
	}
	return &obstacle{refusal: RefusalResumeDelay, reason: fmt.Sprintf("its cordon or pause ended %s ago, which is less than %s",
		s.age(lifted).Round(time.Second), s.t.ResumeDelay)}
}

// standstill holds the conditions that must hold at every step until the taint
// is set, also after the server was stopped.
func (s situation) standstill(n Node) *obstacle {
	if _, listed := s.Config.Servers[n.Name]; !listed {
		return &obstacle{reason: "it is not in the configured list", refusal: RefusalNotConfigured}
	}
	if n.Name == s.Self {
		return &obstacle{reason: "this copy of the controller runs on it", refusal: RefusalOwnNode}
	}
	if n.Cordoned {
		return &obstacle{reason: "it is cordoned, so a person is working on it", refusal: RefusalCordoned}
	}
	if end, there, err := pause(n); there {
		if err != nil {
			return &obstacle{reason: fmt.Sprintf("it is paused, but %q is not a time such as 2026-12-31T18:00:00Z", n.Annotations[AnnotationPauseUntil]), refusal: Refusal(AlertRecord), alert: AlertRecord}
		}
		if s.Now.Before(end) {
			return &obstacle{reason: "it is paused until " + end.Format(time.RFC3339), refusal: RefusalPaused}
		}
	}
	for _, other := range s.Nodes {
		if other.OutOfService && !hasOpenFence(other) {
			return &obstacle{reason: "somebody else has taken node " + other.Name + " out of service", refusal: RefusalForeignTaint}
		}
	}
	ready := 0
	for _, other := range s.Nodes {
		if _, listed := s.Config.Servers[other.Name]; listed && other.Name != n.Name && other.Ready == ReadyTrue {
			ready++
		}
	}
	if total := len(s.Config.Servers); ready < 2 || ready*2 <= total {
		return &obstacle{reason: fmt.Sprintf("only %d of %d configured nodes are Ready", ready, total), refusal: RefusalTooFewReady}
	}
	return nil
}

// otherServer is an obstacle when the configuration names another server than
// the one the fence was opened for.
func (s situation) otherServer(n Node, r record) *obstacle {
	server, listed := s.Config.Servers[n.Name]
	if !listed {
		return &obstacle{reason: "it is not in the configured list"}
	}
	if server.InstanceID != r.instance {
		return &obstacle{reason: fmt.Sprintf("the fence was opened for server %d, but the configuration now names %d", r.instance, server.InstanceID)}
	}
	return nil
}
