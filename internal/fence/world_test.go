package fence_test

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

const (
	pauseUntil = fence.AnnotationPrefix + "pause-until"
	started    = fence.AnnotationPrefix + "fence-started"
	ended      = fence.AnnotationPrefix + "fence-ended"
)

// world is a cluster in memory together with the loop that the Kubernetes part
// of the controller will be: ask for the next step, write, act, ask again.
type world struct {
	t       *testing.T
	now     time.Time
	config  fence.Config
	self    string
	nodes   map[string]*fence.Node
	backend power.Backend
	memory  *power.Memory // nil when backend is something else

	// readOnly makes every write fail, as without a majority of etcd.
	readOnly bool

	power map[string]fence.PowerReport
	calls fence.Calls
	marks fence.Marks

	done   []string // every action but "nothing" and "alert", with repetitions
	alerts map[fence.AlertKind]bool
	inputs []fence.Input // what every decision was made from
	last   fence.Decision
}

func server(number int64) fence.Server {
	return fence.Server{InstanceID: 100 + number, Address: netip.AddrFrom4([4]byte{192, 0, 2, byte(number)})}
}

// newWorld has the given number of nodes, a, b, c and so on, all healthy. The
// controller runs on b.
func newWorld(t *testing.T, size int) *world {
	w := &world{
		t: t, now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), self: "b",
		config: fence.Config{Enforce: true, Servers: map[string]fence.Server{}},
		nodes:  map[string]*fence.Node{},
	}
	w.memory = &power.Memory{Now: func() time.Time { return w.now }}
	w.backend = w.memory
	for i := range size {
		name := string(rune('a' + i))
		w.config.Servers[name] = server(int64(i + 1))
		w.memory.Put(power.MemoryServer{Server: server(int64(i + 1)), State: fence.PowerRunning})
		w.nodes[name] = &fence.Node{Name: name, Ready: fence.ReadyTrue, ReadySince: w.now.Add(-24 * time.Hour),
			BootID: name + "-boot-1", Annotations: map[string]string{}}
	}
	w.newLeader(w.self)
	return w
}

// newLeader forgets everything the controller had in memory.
func (w *world) newLeader(on string) {
	w.self, w.power, w.calls, w.marks = on, map[string]fence.PowerReport{}, fence.Calls{}, fence.Marks{}
	if w.alerts == nil {
		w.alerts = map[fence.AlertKind]bool{}
	}
}

func (w *world) set(name string, ready fence.Ready) {
	w.nodes[name].Ready, w.nodes[name].ReadySince = ready, w.now
}

// lose cuts a node off, with a pod and its volume stuck there.
func (w *world) lose(name string) {
	w.set(name, fence.ReadyUnknown)
	w.nodes[name].TerminatingPod, w.nodes[name].VolumeAttachment = true, true
}

// startServer switches a server on; its node reports at once.
func (w *world) startServer(name string) {
	w.memory.Change(w.config.Servers[name].InstanceID, func(s *power.MemoryServer) { s.State = fence.PowerRunning })
	w.nodes[name].BootID += "+"
	w.nodes[name].TerminatingPod, w.nodes[name].VolumeAttachment = false, false
	w.set(name, fence.ReadyTrue)
}

func (w *world) change(name string, change func(*power.MemoryServer)) {
	w.memory.Change(w.config.Servers[name].InstanceID, change)
}

func (w *world) input() fence.Input {
	in := fence.Input{Now: w.now, Self: w.self, Config: w.config, Power: maps.Clone(w.power), Calls: w.calls, Marks: maps.Clone(w.marks)}
	for _, name := range slices.Sorted(maps.Keys(w.nodes)) {
		n := *w.nodes[name]
		n.Annotations = maps.Clone(n.Annotations)
		in.Nodes = append(in.Nodes, n)
	}
	return in
}

// step asks once and does what the answer says.
func (w *world) step() fence.Decision {
	w.t.Helper()
	w.marks.Look(w.input().Nodes, w.now, true)
	in := w.input()
	w.inputs = append(w.inputs, in)
	d := fence.Decide(in)
	w.last = d
	if again := fence.Decide(in); !reflect.DeepEqual(d, again) {
		w.t.Fatalf("two answers to the same question:\n%+v\n%+v", d, again)
	}
	for _, a := range d.Alerts {
		w.alerts[a.Kind] = true
	}
	if d.Action == fence.ActionNothing || d.Action == fence.ActionAlert {
		return d
	}
	if d.Action != fence.ActionConfirm || len(d.Set)+len(d.Remove) > 0 {
		if w.readOnly {
			return d
		}
		n := w.nodes[d.Node]
		maps.Copy(n.Annotations, d.Set)
		for _, key := range d.Remove {
			delete(n.Annotations, key)
		}
		switch d.Action {
		case fence.ActionTaint:
			n.OutOfService = true
			// Kubernetes now deletes the pods and detaches the volumes.
			n.TerminatingPod, n.VolumeAttachment = false, false
		case fence.ActionClearTaint:
			n.OutOfService = false
		}
	}
	w.done = append(w.done, string(d.Action)+" "+d.Node)
	w.now = w.now.Add(time.Second)
	switch d.Action {
	case fence.ActionStop:
		err := w.backend.Stop(context.Background(), w.config.Servers[d.Node])
		w.calls.Record(err == nil, w.now)
	case fence.ActionConfirm:
		report := w.backend.Status(context.Background(), w.config.Servers[d.Node])
		w.power[d.Node] = report
		w.calls.Record(report.State != fence.PowerNoAnswer, w.now)
	}
	return d
}

// run lets time pass, with a step every five seconds.
func (w *world) run(d time.Duration) {
	w.t.Helper()
	for end := w.now.Add(d); w.now.Before(end); w.now = w.now.Add(4 * time.Second) {
		w.step()
	}
}

// runUntil runs until an action was done and fails after two hours.
func (w *world) runUntil(action fence.Action) {
	w.t.Helper()
	for end := w.now.Add(2 * time.Hour); w.now.Before(end); w.now = w.now.Add(4 * time.Second) {
		if w.step().Action == action {
			return
		}
	}
	w.t.Fatalf("%q never happened; done: %v; last: %+v", action, w.done, w.last)
}

func (w *world) count(action fence.Action) int {
	n := 0
	for _, did := range w.done {
		if strings.HasPrefix(did, string(action)+" ") {
			n++
		}
	}
	return n
}

// changes is what was done apart from reading a status, repetitions of a stop
// included.
func (w *world) changes() string {
	var changes []string
	for _, did := range w.done {
		if !strings.HasPrefix(did, string(fence.ActionConfirm)) {
			changes = append(changes, did)
		}
	}
	return strings.Join(changes, ", ")
}

func (w *world) wantChanges(want string) {
	w.t.Helper()
	if got := w.changes(); got != want {
		w.t.Fatalf("done: %q\nwant: %q\nlast: %+v", got, want, w.last)
	}
}

func (w *world) wantLastRefusal(want fence.Refusal) {
	w.t.Helper()
	if got := w.last.Refused["a"]; got != want {
		w.t.Fatalf("refused: %q, want %q; last: %+v", got, want, w.last)
	}
}

func (w *world) wantAlerts(want ...fence.AlertKind) {
	w.t.Helper()
	got := slices.Sorted(maps.Keys(w.alerts))
	slices.Sort(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		w.t.Fatalf("alerts %v, want %v; last: %+v", got, want, w.last)
	}
}
