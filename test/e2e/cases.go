package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/controller"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

const (
	statefulSet = "statefulset"
	deployment  = "deployment"

	// How long a pod stays on a lost node before Kubernetes tells it to end:
	// Kubernetes' own default, and a shorter time that saves waiting.
	usual = 300
	soon  = 30
)

var apps = []string{statefulSet, deployment}

type oneCase struct {
	name, title string
	dryRun      bool
	seconds     int
	run         func(e *test, ctx context.Context, r *result) error
}

var allCases = []oneCase{
	{"dry-run", "power loss, and the controller only says what it would do", true, usual, (*test).dryRunCase},
	{"power-loss", "power loss, and the controller acts", false, usual, (*test).powerLoss},
	{"cut-off", "the node is cut off and runs on", false, soon, (*test).cutOff},
	{"leader", "the leading copy runs on the lost node", false, soon, (*test).leaderLost},
	{"silent-kubelet", "only the kubelet stops, on the node of the leading copy", false, soon, (*test).silentKubelet},
	{"cordoned", "a cordoned node is lost", false, soon, (*test).cordoned},
	{"contabo", "Contabo is unreachable, answers nonsense, and does not stop the server", false, soon, (*test).contaboFails},
	{"two-down", "two of three nodes lose power", false, soon, (*test).twoDown},
	{"two-silent", "two of three kubelets stop while the API server goes on", false, soon, (*test).twoSilent},
	{"without-fence", "cross-check: the taint is set by hand on a node that still runs", true, soon, (*test).withoutFence},
	{"firewall", "a Service asks for ports in Contabo's firewall and goes again", true, soon, (*test).firewall},
}

func (e *test) play(ctx context.Context, c oneCase) error {
	log.Printf("=== %s: %s", c.name, c.title)
	r := &result{name: c.name, title: c.title}
	e.cases = append(e.cases, r)
	if err := e.waitForCalm(ctx, r); err != nil {
		return err
	}
	busiest, done := e.watchLoad(ctx)
	defer func() {
		done()
		r.note("busiest moment: %.1f programs per processor", *busiest)
		if *busiest > tooBusy {
			r.note("THE TIMES OF THIS CASE ARE DOUBTFUL: the computer was overloaded")
		}
	}()
	if err := e.workload(ctx, c.seconds); err != nil {
		return err
	}
	if err := e.install(ctx, c.dryRun); err != nil {
		return err
	}
	if c.name != "dry-run" && c.name != "power-loss" {
		if err := e.giveBootIDs(ctx); err != nil {
			return err
		}
	}
	return c.run(e, ctx, r)
}

const (
	// With more programs per processor than this, no case starts for a while.
	busy = 2
	// With more than this, etcd waits seconds for the disk, and nodes that are fine
	// are reported as lost.
	tooBusy = 5
)

func (e *test) someLoad(ctx context.Context) (float64, error) {
	var last error
	for _, s := range e.servers {
		load, err := s.load(ctx)
		if err == nil {
			return load, nil
		}
		last = err
	}
	return 0, last
}

// waitForCalm waits up to half an hour while something else keeps the computer busy.
func (e *test) waitForCalm(ctx context.Context, r *result) error {
	began := time.Now()
	for {
		load, err := e.someLoad(ctx)
		if err != nil {
			return err
		}
		if load < busy || time.Since(began) > 30*time.Minute {
			if waited := time.Since(began); waited > time.Minute {
				r.note("waited %s for the computer to be less busy", waited.Round(time.Second))
			}
			return nil
		}
		if err := pause(ctx, 15*time.Second); err != nil {
			return err
		}
	}
}

// watchLoad notes the highest load until done is called.
func (e *test) watchLoad(ctx context.Context) (busiest *float64, done func()) {
	ctx, cancel := context.WithCancel(ctx)
	busiest, ended := new(float64), make(chan struct{})
	go func() {
		defer close(ended)
		for pause(ctx, 20*time.Second) == nil {
			if load, err := e.someLoad(ctx); err == nil {
				*busiest = max(*busiest, load)
			}
		}
	}()
	return busiest, func() { cancel(); <-ended }
}

// giveBootIDs lets every later start of a node give it a new boot id. The case
// "return" first shows what happens without that.
func (e *test) giveBootIDs(ctx context.Context) error {
	for _, s := range e.servers {
		if _, err := s.do(ctx, ownBootID); err != nil {
			return err
		}
	}
	return nil
}

// loss is a node that is about to be lost.
type loss struct {
	*server
	pods map[string]string // app to the uid of its pod
	from time.Time         // of the volumes' lines that count
}

// What marks are called; most are per app.
const (
	silent    = "the node is reported as lost (Ready is Unknown)"
	intent    = "the controller has written its intent"
	taint     = "the taint is set"
	takeover  = "another copy of the controller leads"
	told      = ": the pod is told to end"
	gone      = ": the old pod is gone"
	detached  = ": the VolumeAttachment of the lost node is gone"
	created   = ": a new pod exists"
	attached  = ": the volume is attached to another node"
	runsAgain = ": the new pod runs"
)

// prepare puts the writers on a server and starts to watch for what will happen.
func (e *test) prepare(ctx context.Context, r *result, on *server) (*loss, error) {
	if err := e.place(ctx, on); err != nil {
		return nil, err
	}
	if err := e.eventually(ctx, "a copy of the controller leads", 4*time.Minute, e.led); err != nil {
		return nil, err
	}
	now := e.observer.now()
	l := &loss{server: on, pods: map[string]string{}, from: time.Now()}
	leader := now.leader()
	m := &marks{is: map[string]func(state) bool{
		silent:   func(s state) bool { return s.ready(on.name) == corev1.ConditionUnknown },
		intent:   func(s state) bool { return s.fenced(on.name) },
		taint:    func(s state) bool { return s.tainted(on.name) },
		takeover: func(s state) bool { p := s.leader(); return p != nil && p.UID != leader.UID },
	}, names: []string{silent, intent, taint, takeover}}
	for _, app := range apps {
		uid := string(now.newest(app, "").UID)
		l.pods[app] = uid
		volume := app
		for what, is := range map[string]func(state) bool{
			told:      func(s state) bool { p := s.pod(uid); return p != nil && p.DeletionTimestamp != nil },
			gone:      func(s state) bool { return s.pod(uid) == nil },
			detached:  func(s state) bool { return !s.attached(volume, on.name) },
			created:   func(s state) bool { return s.newest(app, uid) != nil },
			attached:  func(s state) bool { p := s.newest(app, uid); return p != nil && s.attached(volume, p.Spec.NodeName) },
			runsAgain: func(s state) bool { return podReady(s.newest(app, uid)) },
		} {
			m.is[app+what] = is
			m.names = append(m.names, app+what)
		}
	}
	slices.Sort(m.names[4:])
	// A few writes from before the fault.
	time.Sleep(3 * time.Second)
	r.note("lost: %s; before the fault the controller led on %s, Kubernetes' controller manager on %s", on.name, leader.Spec.NodeName,
		strings.Split(now.leases["kube-controller-manager"], "_")[0])
	m.from = time.Now()
	r.fault = m.from
	e.observer.watch(m)
	return l, nil
}

func (e *test) seen(name string) func() bool {
	return func() bool { _, seen := e.observer.when(name); return seen }
}

func (e *test) moved() bool {
	return e.seen(statefulSet+runsAgain)() && e.seen(deployment+runsAgain)()
}

func (e *test) other(than ...string) *server {
	for _, s := range e.servers {
		if !slices.Contains(than, s.name) {
			return s
		}
	}
	return nil
}

func (e *test) named(name string) *server {
	i := slices.IndexFunc(e.servers, func(s *server) bool { return s.name == name })
	return e.servers[i]
}

func (e *test) leadersServer() *server { return e.named(e.observer.now().leader().Spec.NodeName) }

// notLeading prefers the server the writers are already on.
func (e *test) notLeading() *server {
	if on := e.workloadOn(); on != "" && on != e.leadersServer().name {
		return e.named(on)
	}
	return e.other(e.leadersServer().name)
}

// rows takes over everything that was seen.
func (e *test) rows(r *result, l *loss) {
	for _, name := range e.observer.marks.names {
		if at, seen := e.observer.when(name); seen {
			r.row(name, at)
		}
	}
	stops, readings := e.contabo.since(r.fault, l.server)
	for i, s := range stops {
		if i < 3 {
			r.row(fmt.Sprintf("Contabo receives stop %d", i+1), s.at)
		}
	}
	if off, there := e.contabo.offSince(l.server); there {
		r.row("the server is really off", off)
	}
	tainted, isTainted := e.observer.when(taint)
	var stopped []time.Time
	for _, one := range readings {
		if one.status == "stopped" && len(stops) > 0 && one.at.After(stops[len(stops)-1].at) && (!isTainted || one.at.Before(tainted)) {
			stopped = append(stopped, one.at)
		}
	}
	if len(stopped) > 0 {
		r.row("Contabo answers \"stopped\" for the first time", stopped[0])
	}
	if len(stopped) > 1 {
		r.row("Contabo answers \"stopped\", the last time before the taint", stopped[len(stopped)-1])
	}
}

// volumes counts what happened to the writes and checks that none was lost.
func (e *test) volumes(r *result, l *loss, wantClean bool) map[string]writes {
	all := map[string]writes{}
	for _, app := range apps {
		onVolume, confirmed, damaged, err := readWrites(e.work+"/shared", app, l.from)
		if err != nil {
			r.check(false, "the volume of the %s cannot be read: %v", app, err)
			continue
		}
		w := analyse(onVolume, confirmed, r.fault, l.pods[app])
		w.damaged = damaged
		all[app] = w
		text := fmt.Sprintf("%s: %d writes confirmed, %d lost, %d duplicated, %d by the old pod behind the first one of the new pod, %d lines damaged",
			app, w.confirmed, w.lost, w.duplicated, w.late, w.damaged)
		if wantClean {
			r.check(w.confirmed > 0 && w.lost+w.duplicated+w.late+w.damaged == 0, "%s", text)
		} else {
			r.note("%s", text)
		}
		if !w.lastOld.IsZero() {
			r.row(app+": last write of the old pod", w.lastOld)
		}
		if !w.firstNew.IsZero() {
			r.row(app+": FIRST WRITE OF THE NEW POD", w.firstNew)
			r.note("%s: %.1f seconds without a write", app, w.firstNew.Sub(w.lastOld).Seconds())
		}
	}
	return all
}

// fenceChecks holds what every finished fence must have done, in this order.
func (e *test) fenceChecks(r *result, l *loss) {
	stops, readings := e.contabo.since(r.fault, l.server)
	off, isOff := e.contabo.offSince(l.server)
	tainted, isTainted := e.observer.when(taint)
	written, isWritten := e.observer.when(intent)
	r.check(isWritten && len(stops) > 0 && !written.After(stops[0].at.Add(time.Second)), "the intent was written before the stop")
	r.check(isOff && isTainted && off.Before(tainted), "the server was really off before the taint was set")
	var proofs []time.Time
	for _, one := range readings {
		if isOff && isTainted && one.status == "stopped" && !one.at.Before(off) && one.at.Before(tainted) {
			proofs = append(proofs, one.at)
		}
	}
	r.check(len(proofs) >= 2 && proofs[len(proofs)-1].Sub(proofs[0]) >= 14*time.Second, "Contabo said \"stopped\" at least twice, 15 seconds apart, before the taint")
	for _, app := range apps {
		p := e.observer.now().newest(app, l.pods[app])
		r.check(podReady(p) && p.Spec.NodeName != l.name, "the pod of the %s runs on another node", app)
		if w := p; w != nil {
			r.note("%s: %s -> %s", app, l.name, p.Spec.NodeName)
		}
	}
	e.onlyThisOne(r, l)
}

// onlyThisOne is that no other server was touched.
func (e *test) onlyThisOne(r *result, l *loss) {
	for _, s := range e.servers {
		if s == l.server {
			continue
		}
		if stops, _ := e.contabo.since(r.fault, s); len(stops) > 0 {
			r.check(false, "%s was stopped too", s.name)
		}
	}
}

// untouched is what must hold as long as the controller may not act.
func (e *test) untouched(r *result, when string) {
	stops, _ := e.contabo.since(r.fault, nil)
	r.check(len(stops) == 0, "%s: no server was stopped", when)
	_, isTainted := e.observer.when(taint)
	r.check(!isTainted, "%s: no taint", when)
	r.check(!e.seen(statefulSet+runsAgain)(), "%s: no second pod of the StatefulSet runs", when)
}

func (e *test) events(ctx context.Context, r *result, l *loss) string {
	events, err := e.client.CoreV1().Events("default").List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Node,involvedObject.name=" + l.name})
	if err != nil {
		r.note("events cannot be read: %v", err)
		return ""
	}
	slices.SortFunc(events.Items, func(a, b corev1.Event) int { return a.FirstTimestamp.Compare(b.FirstTimestamp.Time) })
	var all []string
	for _, one := range events.Items {
		if one.Source.Component == controller.Name && !one.LastTimestamp.Time.Before(r.fault.Truncate(time.Second)) {
			all = append(all, one.Reason+": "+one.Message)
		}
	}
	return strings.Join(all, "\n")
}

func (e *test) tell(r *result, events string) {
	for text := range strings.Lines(events) {
		r.note("event %s", strings.TrimSpace(text))
	}
	r.note("alerts: %v", e.observer.allAlerts())
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(d):
		return nil
	}
}

// entriesAreChecked is the reading at the start: known before any node is lost.
func (e *test) entriesAreChecked(ctx context.Context, r *result) {
	for _, p := range e.observer.now().copies {
		is := func() bool {
			return strings.Count(e.observer.metrics(ctx, p.Name), `result="ok"} 1`) == len(e.servers)
		}
		r.check(e.eventually(ctx, "checked", time.Minute, is) == nil, "the copy on %s has checked login, ids and addresses of all servers", p.Spec.NodeName)
	}
}

func (e *test) dryRunCase(ctx context.Context, r *result) error {
	e.entriesAreChecked(ctx, r)
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	if err := l.powerOff(ctx); err != nil {
		return err
	}
	// Five minutes until the pods are told to end, the six after which Kubernetes
	// is known to detach a volume by force, and enough to see that nothing follows.
	if err := pause(ctx, time.Until(r.fault.Add(17*time.Minute))); err != nil {
		return err
	}
	e.untouched(r, "17 minutes after the fault")
	now := e.observer.now()
	r.check(!now.fenced(l.name), "nothing is written on the node")
	r.check(now.pod(l.pods[statefulSet]) != nil && now.newest(statefulSet, l.pods[statefulSet]) == nil, "the StatefulSet's pod is still stuck, and there is no new one")
	r.check(now.attached(statefulSet, l.name), "its volume is still attached to the lost node")
	p := now.newest(deployment, l.pods[deployment])
	r.check(p != nil && !podReady(p) && now.pod(l.pods[deployment]) != nil && now.attached(deployment, l.name),
		"the Deployment has a new pod, which waits for the volume: the old pod and the attachment are still there")
	if p != nil {
		r.note("the Deployment's new pod: %s", e.whyNotRunning(ctx, p))
	}
	events := e.events(ctx, r, l)
	r.check(strings.Contains(events, "FenceDryRun: dry run, would do"), "an event says what it would do")

	// What a person can do without the controller.
	forced := time.Now()
	r.row("deployment: a person deletes the old pod by force", forced)
	if err := e.client.CoreV1().Pods(namespace).Delete(ctx, now.pod(l.pods[deployment]).Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64)}); err != nil {
		return err
	}
	if err := e.eventually(ctx, "the Deployment's new pod runs", 10*time.Minute, e.seen(deployment+runsAgain)); err != nil {
		return err
	}
	free, _ := e.observer.when(deployment + detached)
	r.note("Deployment: the volume was detached %.0f seconds after the old pod was deleted by force", free.Sub(forced).Seconds())
	if err := pause(ctx, 5*time.Second); err != nil {
		return err
	}
	e.rows(r, l)
	e.volumes(r, l, true)
	e.tell(r, events)
	return e.heal(ctx)
}

func (e *test) whyNotRunning(ctx context.Context, p *corev1.Pod) string {
	events, err := e.client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.uid=" + string(p.UID)})
	if err != nil {
		return err.Error()
	}
	for _, one := range slices.Backward(events.Items) {
		if one.Type == corev1.EventTypeWarning {
			return one.Reason + ": " + one.Message
		}
	}
	return "no warning about the new pod"
}

// fenced waits for a whole fence and checks it.
func (e *test) wholeFence(ctx context.Context, r *result, l *loss, limit time.Duration) error {
	err := e.eventually(ctx, "both pods run on another node", limit, e.moved)
	if err == nil {
		// A few writes of the new pods, and time for a late one of the old.
		err = pause(ctx, 10*time.Second)
	}
	e.rows(r, l)
	if err != nil {
		e.tell(r, e.events(ctx, r, l))
		return err
	}
	e.fenceChecks(r, l)
	e.volumes(r, l, true)
	e.tell(r, e.events(ctx, r, l))
	return nil
}

func (e *test) powerLoss(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	if err := l.powerOff(ctx); err != nil {
		return err
	}
	if err := e.wholeFence(ctx, r, l, 15*time.Minute); err != nil {
		return err
	}
	back := &result{name: "return", title: "the server is started again"}
	e.cases = append(e.cases, back)
	return e.comesBack(ctx, back, l)
}

// comesBack starts a fenced server three times, each time with one more of the
// conditions for taking the node back.
func (e *test) comesBack(ctx context.Context, r *result, l *loss) error {
	isReady := func() bool { return e.observer.now().ready(l.name) == corev1.ConditionTrue }
	start := func(status contabo.InstanceStatus) error {
		if err := l.powerOff(ctx); err != nil {
			return err
		}
		if err := e.eventually(ctx, "the node is lost", 5*time.Minute, func() bool { return !isReady() }); err != nil {
			return err
		}
		if err := e.contabo.start(ctx, l.server); err != nil {
			return err
		}
		e.contabo.say(l.server, status)
		return e.eventually(ctx, "the node is Ready", 10*time.Minute, isReady)
	}
	stays := func(why string) error {
		// Three times what the program waits for a node to stay Ready.
		if err := pause(ctx, 90*time.Second); err != nil {
			return err
		}
		r.check(isReady() && e.observer.now().tainted(l.name), "%s: the node has been Ready for 90 seconds and the taint stays", why)
		r.check(e.observer.alerted(string(fence.AlertReturn), l.server), "%s: the alert \"return\" is reported", why)
		return nil
	}
	watch := func() { e.observer.watch(&marks{from: time.Now(), is: map[string]func(state) bool{}}) }

	r.fault = time.Now()
	before := e.observer.now().node(l.name).Status.NodeInfo.BootID
	watch()
	if err := start(contabo.InstanceStatusRunning); err != nil {
		return err
	}
	if after := e.observer.now().node(l.name).Status.NodeInfo.BootID; after == before {
		r.note("a container that is started again reports the boot id of before (%s), because the kernel went on", before)
	} else {
		r.note("the boot id changed from %s to %s without help", before, after)
	}
	if err := stays("same boot id"); err != nil {
		return err
	}

	if err := e.giveBootIDs(ctx); err != nil {
		return err
	}
	watch()
	if err := start(contabo.InstanceStatusStopped); err != nil {
		return err
	}
	r.check(e.observer.now().node(l.name).Status.NodeInfo.BootID != before, "with a boot id of its own the node reports a new one")
	if err := stays("Contabo still says \"stopped\""); err != nil {
		return err
	}

	e.contabo.say(l.server, contabo.InstanceStatusRunning)
	said := time.Now()
	if err := e.eventually(ctx, "the taint is taken away", 3*time.Minute, func() bool { return !e.observer.now().tainted(l.name) }); err != nil {
		return err
	}
	r.check(true, "all conditions hold: the taint was taken away %.0f seconds after Contabo said \"running\"", time.Since(said).Seconds())
	e.tell(r, e.events(ctx, r, l))
	return e.heal(ctx)
}

func (e *test) cutOff(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	if err := l.cutOff(ctx); err != nil {
		return err
	}
	if err := e.wholeFence(ctx, r, l, 10*time.Minute); err != nil {
		return err
	}
	for _, app := range apps {
		onVolume, confirmed, _, err := readWrites(e.work+"/shared", app, l.from)
		if err != nil {
			return err
		}
		w := analyse(onVolume, confirmed, r.fault, l.pods[app])
		off, _ := e.contabo.offSince(l.server)
		r.check(w.afterFault > 60, "%s: the old pod wrote on after it was cut off (%d times)", app, w.afterFault)
		r.check(!w.lastOld.After(off.Add(time.Second)), "%s: and no more once its server was off", app)
	}
	return e.heal(ctx)
}

func (e *test) leaderLost(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.leadersServer())
	if err != nil {
		return err
	}
	if err := l.powerOff(ctx); err != nil {
		return err
	}
	if err := e.wholeFence(ctx, r, l, 10*time.Minute); err != nil {
		return err
	}
	r.check(e.seen(takeover)(), "another copy took over")
	return e.heal(ctx)
}

// silentKubelet leaves the leading copy running and able to reach the API server,
// but it may not touch its own node. It loses its leadership all the same: once its
// pod was told to end, Kubernetes soon refuses the pod's login.
func (e *test) silentKubelet(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.leadersServer())
	if err != nil {
		return err
	}
	if _, err := l.do(ctx, "systemctl stop kubelet"); err != nil {
		return err
	}
	if err := e.wholeFence(ctx, r, l, 8*time.Minute); err != nil {
		return err
	}
	r.check(e.seen(takeover)(), "another copy took over")
	return e.heal(ctx)
}

func (e *test) leadersMetrics(ctx context.Context) string {
	leader := e.observer.now().leader()
	if leader == nil {
		return ""
	}
	return e.observer.metrics(ctx, leader.Name)
}

func (e *test) cordoned(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	if err := e.cordon(ctx, l.server, true); err != nil {
		return err
	}
	if err := l.powerOff(ctx); err != nil {
		return err
	}
	if err := e.eventually(ctx, "the pod is told to end", 5*time.Minute, e.seen(statefulSet+told)); err != nil {
		return err
	}
	// Without the cordon the server would be off after a fraction of this.
	if err := pause(ctx, 4*time.Minute); err != nil {
		return err
	}
	e.untouched(r, "4 minutes after the pod was stuck")
	events := e.events(ctx, r, l)
	r.check(strings.Contains(events, "NotFenced") && strings.Contains(events, "it is cordoned"), "an event says that the cordon is the reason")
	r.note("alerts in the metrics while it was cordoned: %v", e.observer.allAlerts())
	// This is what the example alert ContaboLostNodeCordoned selects.
	refused := fmt.Sprintf("\ncontabo_ccm_not_fenced{node=%q,reason=%q} 1\n", l.name, fence.RefusalCordoned)
	r.check(strings.Contains(e.leadersMetrics(ctx), refused), "the metric behind the alert for a cordoned node is 1")

	// The cordon was the only thing in the way, but the node gets a minute more
	// (timing.resumeDelay), in case its server still starts.
	free := time.Now()
	if err := e.cordon(ctx, l.server, false); err != nil {
		return err
	}
	if err := pause(ctx, 45*time.Second); err != nil {
		return err
	}
	e.untouched(r, "45 seconds after the cordon was gone")
	if err := e.wholeFence(ctx, r, l, 10*time.Minute); err != nil {
		return err
	}
	metrics := e.leadersMetrics(ctx)
	r.check(strings.Contains(metrics, "\ncontabo_ccm_leading 1\n") && !strings.Contains(metrics, "\ncontabo_ccm_not_fenced{"), "and it is gone after the fence")
	if at, seen := e.observer.when(taint); seen {
		r.note("after the cordon was taken away at %.0f seconds, the taint was set %.0f seconds later", free.Sub(r.fault).Seconds(), at.Sub(free).Seconds())
	}
	return e.heal(ctx)
}

func (e *test) contaboFails(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	restarts := func() (n int32) {
		for _, p := range e.observer.now().copies {
			for _, c := range p.Status.ContainerStatuses {
				n += c.RestartCount
			}
		}
		return n
	}
	before := restarts()
	e.contabo.close()
	if err := l.cutOff(ctx); err != nil {
		return err
	}
	if err := e.eventually(ctx, "the pod is told to end", 5*time.Minute, e.seen(statefulSet+told)); err != nil {
		return err
	}
	if err := pause(ctx, 5*time.Minute); err != nil {
		return err
	}
	e.untouched(r, "5 minutes with Contabo unreachable")
	r.check(e.observer.alerted(string(fence.AlertPowerBackend), l.server), "the alert \"power-backend\" is reported")
	r.check(restarts() > before, "a leader that got no answer gave up (%d restarts)", restarts()-before)

	e.contabo.be(nonsense)
	if err := e.contabo.open(ctx); err != nil {
		return err
	}
	confused := time.Now()
	if err := pause(ctx, 5*time.Minute); err != nil {
		return err
	}
	e.untouched(r, "5 minutes of nonsense")
	r.check(e.observer.alerted(string(fence.AlertPowerStatus), l.server), "the alert \"power-status\" is reported")
	r.note("nonsense answered: %s", e.contabo.nonsenseSince(confused, l.server))

	e.contabo.be(deaf)
	if err := e.eventually(ctx, "stops are sent", 8*time.Minute, func() bool { stops, _ := e.contabo.since(r.fault, l.server); return len(stops) >= 3 }); err != nil {
		return err
	}
	if err := pause(ctx, time.Minute); err != nil {
		return err
	}
	r.check(!e.seen(taint)(), "stops are accepted and change nothing: no taint after %d stops", func() int { stops, _ := e.contabo.since(r.fault, l.server); return len(stops) }())
	r.check(e.observer.alerted(string(fence.AlertNotStopping), l.server), "the alert \"not-stopping\" is reported")

	e.contabo.be(nonsense)
	confused = time.Now()
	if err := pause(ctx, 2*time.Minute); err != nil {
		return err
	}
	r.check(!e.seen(taint)(), "nonsense after the stops: no taint")
	r.note("nonsense answered after the stops: %s", e.contabo.nonsenseSince(confused, l.server))
	on, err := l.running(ctx)
	r.check(on && err == nil, "the server ran all this time")

	e.contabo.be(normal)
	r.note("Contabo works again from %.0f seconds on", time.Since(r.fault).Seconds())
	if err := e.wholeFence(ctx, r, l, 10*time.Minute); err != nil {
		return err
	}
	return e.heal(ctx)
}

func (e *test) twoDown(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	second := e.other(l.name, e.leadersServer().name)
	r.note("lost too: %s; the leading copy is on the node that is left", second.name)
	if err := l.powerOff(ctx); err != nil {
		return err
	}
	if err := second.powerOff(ctx); err != nil {
		return err
	}
	if err := pause(ctx, 10*time.Second); err != nil {
		return err
	}
	answered := 0
	for end := r.fault.Add(5 * time.Minute); time.Now().Before(end); {
		if e.observer.answers() {
			answered++
		}
		if err := pause(ctx, time.Second); err != nil {
			return err
		}
	}
	r.note("the API server answered %d of about 290 questions: without two of three members etcd answers nobody", answered)
	stops, readings := e.contabo.since(r.fault, nil)
	r.check(len(stops) == 0, "5 minutes: no server was stopped")
	r.note("servers were read %d times meanwhile", len(readings))
	if err := e.heal(ctx); err != nil {
		return err
	}
	stops, _ = e.contabo.since(r.fault, nil)
	r.check(len(stops) == 0 && !e.seen(taint)(), "after both came back: no stop and no taint")
	e.rows(r, l)
	e.volumes(r, l, true)
	e.tell(r, e.events(ctx, r, l))
	return nil
}

func (e *test) twoSilent(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	second := e.other(l.name, e.leadersServer().name)
	r.note("silent too: %s; the leading copy is on the third node", second.name)
	for _, s := range []*server{l.server, second} {
		if _, err := s.do(ctx, "systemctl stop kubelet"); err != nil {
			return err
		}
	}
	if err := e.eventually(ctx, "the pod is told to end", 5*time.Minute, e.seen(statefulSet+told)); err != nil {
		return err
	}
	if err := pause(ctx, 4*time.Minute); err != nil {
		return err
	}
	e.untouched(r, "4 minutes after the pod was stuck")
	// With several nodes lost, one event on the first of them has all reasons.
	reason := l.name + ": only 1 of 3 configured nodes are Ready"
	told := ""
	for _, s := range []*server{l.server, second} {
		if strings.Contains(e.events(ctx, r, &loss{server: s}), reason) {
			told = s.name
		}
	}
	r.check(told != "", "an event on one of the two nodes says that too few nodes are Ready")
	r.note("that event is on %s", told)

	// With the second node back there is a majority again.
	if _, err := second.do(ctx, "systemctl start kubelet"); err != nil {
		return err
	}
	r.note("the second node came back at %.0f seconds", time.Since(r.fault).Seconds())
	if err := e.wholeFence(ctx, r, l, 10*time.Minute); err != nil {
		return err
	}
	return e.heal(ctx)
}

// withoutFence does what the program must never do, to show that this test would
// notice: two pods write to one volume.
func (e *test) withoutFence(ctx context.Context, r *result) error {
	l, err := e.prepare(ctx, r, e.notLeading())
	if err != nil {
		return err
	}
	if err := l.cutOff(ctx); err != nil {
		return err
	}
	if err := e.eventually(ctx, "the pod is told to end", 5*time.Minute, e.seen(statefulSet+told)); err != nil {
		return err
	}
	if err := e.patch(ctx, l.name, fmt.Sprintf(`{"spec":{"taints":[{"key":%q,"value":%q,"effect":%q}]}}`, fence.TaintKey, fence.TaintValue, fence.TaintEffect)); err != nil {
		return err
	}
	if err := e.eventually(ctx, "both pods run on another node", 5*time.Minute, e.moved); err != nil {
		return err
	}
	if err := pause(ctx, 15*time.Second); err != nil {
		return err
	}
	e.rows(r, l)
	for app, w := range e.volumes(r, l, false) {
		r.check(w.late > 0 && w.duplicated > 0, "%s: the test notices two pods writing at once", app)
	}
	stops, _ := e.contabo.since(r.fault, nil)
	r.check(len(stops) == 0, "the program did not take part")
	if err := l.powerOff(ctx); err != nil {
		return err
	}
	if err := e.patch(ctx, l.name, `{"spec":{"taints":null}}`); err != nil {
		return err
	}
	return e.heal(ctx)
}
