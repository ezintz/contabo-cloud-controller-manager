package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/kubetest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

func TestMain(m *testing.M) { kubetest.Main(m) }

// play is a cluster with the nodes a, b and c, the stand-in for Contabo and the
// copy of the controller that leads. Its clock moves only when a test moves it.
type play struct {
	t       *testing.T
	mu      sync.Mutex
	now     time.Time
	cluster *kubetest.Cluster
	fake    *fakeapi.Server
	options Options
	c       *Controller

	events []string // "reason node"
	texts  []string
	gaveUp int
}

func (p *play) clock() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now
}

func (p *play) pass(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = p.now.Add(d)
}

// play records events itself.
func (p *play) Event(object runtime.Object, _, reason, message string) {
	p.events = append(p.events, reason+" "+object.(*corev1.ObjectReference).Name)
	p.texts = append(p.texts, message)
}
func (p *play) Eventf(object runtime.Object, kind, reason, format string, args ...any) {
	p.Event(object, kind, reason, fmt.Sprintf(format, args...))
}
func (p *play) AnnotatedEventf(object runtime.Object, _ map[string]string, kind, reason, format string, args ...any) {
	p.Event(object, kind, reason, fmt.Sprintf(format, args...))
}

const firstID = 203456781

func start(t *testing.T) *play {
	p := &play{t: t, now: time.Now().Truncate(time.Second)}
	p.cluster = kubetest.New(t, p.now, "a", "b", "c")
	fake, client := fakeapitest.Start(t, p.clock)
	p.fake = fake
	servers := map[string]fence.Server{}
	for i, name := range []string{"a", "b", "c"} {
		address := fmt.Sprintf("192.0.2.%d", i+1)
		servers[name] = fence.Server{InstanceID: firstID + int64(i), Address: netip.MustParseAddr(address)}
		fake.AddInstance(firstID+int64(i), address)
	}
	p.options = Options{
		Config: fence.Config{Enforce: true, Servers: servers}, Self: "b",
		Backend: &power.Contabo{Client: client, Now: p.clock}, Client: p.cluster.Interface, Events: p,
		Metrics: NewMetrics(false, p.clock), ActWithin: 15 * time.Second, Now: p.clock,
		GiveUp: func(string) { p.gaveUp++ },
	}
	p.lead("b")
	return p
}

// lead makes a new copy the leader, on another node or the same one.
func (p *play) lead(on string) {
	p.options.Self = on
	p.c = New(p.options)
}

func (p *play) step() {
	again := p.c.Step(p.t.Context())
	if again <= 0 {
		p.t.Fatalf("the next step is due in %s", again)
	}
	p.pass(again)
}

// until takes steps until an event was sent, for at most two hours.
func (p *play) until(event string) {
	p.t.Helper()
	from := len(p.events)
	for end := p.clock().Add(2 * time.Hour); p.clock().Before(end); {
		p.step()
		if slices.Contains(p.events[from:], event) {
			return
		}
	}
	p.t.Fatalf("%q never happened: %v\n%s", event, p.events, strings.Join(p.texts, "\n"))
}

func (p *play) steps(d time.Duration) {
	for end := p.clock().Add(d); p.clock().Before(end); {
		p.step()
	}
}

func (p *play) tainted(name string) bool {
	return slices.ContainsFunc(p.cluster.Node(name).Spec.Taints, func(t corev1.Taint) bool { return t.Key == fence.TaintKey })
}

// actions leaves only what changed something.
func (p *play) actions() string {
	var done []string
	for _, e := range p.events {
		if reason, _, _ := strings.Cut(e, " "); slices.Contains(slices.Collect(maps.Values(actionEvents)), reason) {
			done = append(done, e)
		}
	}
	return strings.Join(done, ", ")
}

const wholeFence = "FenceOpened a, ServerStopped a, ServerStatusRead a, NodeOutOfService a"

func TestWholeFence(t *testing.T) {
	p := start(t)
	other := corev1.Taint{Key: "example.com/kept", Effect: corev1.TaintEffectNoSchedule}
	p.cluster.Change("a", func(n *corev1.Node) {
		n.Spec.Taints = []corev1.Taint{other}
		n.Annotations["example.com/kept"] = "yes"
	})
	p.steps(5 * time.Minute)
	if len(p.events) != 0 || p.fake.Calls("retrieveInstance") != 0 {
		t.Fatalf("a healthy cluster: %v", p.events)
	}

	p.cluster.Lose("a", p.clock())
	p.steps(9 * time.Minute)
	if p.fake.Calls("stop") != 0 || p.actions() != "" {
		t.Fatalf("too early: %v", p.events)
	}
	if !slices.Contains(p.events, "NotFenced a") {
		t.Errorf("nobody was told why nothing happens: %v", p.events)
	}

	p.until("NodeOutOfService a")
	if got := p.actions(); got != wholeFence {
		t.Fatalf("got %s", got)
	}
	if p.fake.Status(firstID) != contabo.InstanceStatusStopped || p.fake.Calls("stop") != 1 || !p.tainted("a") || p.tainted("b") || p.tainted("c") {
		t.Fatal("not only the server of node a is off and tainted")
	}
	if err := testutil.CollectAndCompare(p.options.Metrics, strings.NewReader(`
# HELP contabo_ccm_actions_total Steps of a fence, by result: done, failed (the stop), conflict or write-failed (the Node could not be changed, so nothing was done).
# TYPE contabo_ccm_actions_total counter
contabo_ccm_actions_total{action="confirm",result="done"} 1
contabo_ccm_actions_total{action="record-intent",result="done"} 1
contabo_ccm_actions_total{action="stop",result="done"} 1
contabo_ccm_actions_total{action="taint",result="done"} 1
`), "contabo_ccm_actions_total"); err != nil {
		t.Error(err)
	}

	// Kubernetes releases the pod; the taint has to stay while the server is off.
	p.cluster.Release("a")
	p.steps(30 * time.Minute)
	if !p.tainted("a") {
		t.Fatal("the taint is gone although the server is off")
	}

	p.fake.Pass(firstID, fakeapi.Step{Status: contabo.InstanceStatusRunning})
	p.cluster.Return("a", p.clock(), true)
	p.steps(time.Minute)
	if !p.tainted("a") {
		t.Fatal("the taint is gone before the node was Ready for two minutes")
	}
	p.until("NodeBackInService a")
	n := p.cluster.Node("a")
	if len(n.Spec.Taints) != 1 || n.Spec.Taints[0].Key != other.Key || n.Annotations["example.com/kept"] != "yes" {
		t.Errorf("somebody else's taint or annotation was touched: %v %v", n.Spec.Taints, n.Annotations)
	}
	for key := range n.Annotations {
		if strings.HasPrefix(key, fence.AnnotationPrefix) && key != fence.AnnotationPrefix+"fence-ended" {
			t.Errorf("%s is left over", key)
		}
	}
	if p.fake.Calls("start") != 0 || p.fake.Calls("restart") != 0 {
		t.Error("it switched a server on")
	}
}

// The Node changes between the reading and the write. Nothing may be done then,
// and the next step decides on what the Node says now.
func TestWriteConflict(t *testing.T) {
	for _, before := range []string{"", "FenceOpened a", "ServerStatusRead a"} {
		t.Run("after "+before, func(t *testing.T) {
			p := start(t)
			p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
			if before != "" {
				p.until(before)
			}
			done, stops, conflicts := p.actions(), p.fake.Calls("stop"), 0
			p.options.Client = p.cluster.Through(func(r *http.Request) error {
				if r.Method == http.MethodPatch {
					conflicts++
					p.cluster.Change("a", func(n *corev1.Node) { n.Annotations["example.com/changed"] = fmt.Sprint(conflicts) })
				}
				return nil
			})
			p.lead("b")
			p.steps(4 * time.Minute)
			if conflicts < 3 {
				t.Fatalf("only %d writes were tried", conflicts)
			}
			if p.actions() != done || p.fake.Calls("stop") != stops || p.tainted("a") {
				t.Fatalf("it acted without having written it down: %s", p.actions())
			}
			if got := testutil.ToFloat64(p.options.Metrics.actions.WithLabelValues("taint", "conflict")) +
				testutil.ToFloat64(p.options.Metrics.actions.WithLabelValues("record-intent", "conflict")) +
				testutil.ToFloat64(p.options.Metrics.actions.WithLabelValues("stop", "conflict")) +
				testutil.ToFloat64(p.options.Metrics.actions.WithLabelValues("confirm", "conflict")); int(got) != conflicts {
				t.Errorf("%v conflicts are counted, %d happened", got, conflicts)
			}

			p.options.Client = p.cluster.Interface
			p.lead("b")
			p.until("NodeOutOfService a")
		})
	}
}

// Without a majority behind the API server every write fails, while reading
// from a cache may go on.
func TestNothingHappensWithoutAWrite(t *testing.T) {
	p := start(t)
	p.options.Client = p.cluster.Through(func(r *http.Request) error {
		if r.Method != http.MethodGet {
			return errors.New("etcdserver: request timed out")
		}
		return nil
	})
	p.lead("b")
	p.cluster.Lose("a", p.clock().Add(-time.Hour))
	p.steps(time.Hour)
	if p.fake.Calls("stop") != 0 || p.actions() != "" {
		t.Errorf("done: %s", p.actions())
	}
}

// Another copy leads after every single step, with nothing in its memory.
func TestTakeoverAfterEveryStep(t *testing.T) {
	p := start(t)
	p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
	copies := []string{"b", "c"}
	seen := len(p.events)
	for i := 0; !p.tainted("a"); i++ {
		if i > 40 {
			t.Fatalf("no end: %v", p.events)
		}
		// A copy needs a step to read the server's status and one to use it.
		for tries := 0; len(p.events) == seen && tries < 20; tries++ {
			p.step()
		}
		seen = len(p.events)
		p.lead(copies[i%2])
	}
	if got := p.actions(); got != wholeFence {
		t.Errorf("got %s", got)
	}
	p.cluster.Release("a")
	p.fake.Pass(firstID, fakeapi.Step{Status: contabo.InstanceStatusRunning})
	p.cluster.Return("a", p.clock(), true)
	p.lead("c")
	p.until("NodeBackInService a")
	if p.fake.Calls("stop") != 1 {
		t.Errorf("%d stops", p.fake.Calls("stop"))
	}
}

// The first copy dies after writing that it stops the server and before asking
// Contabo to. The next one cannot know and has to stop it again.
func TestTakeoverBetweenWriteAndStop(t *testing.T) {
	p := start(t)
	p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
	p.until("FenceOpened a")
	alive := p.options.Backend
	p.options.Backend = dies{alive}
	p.lead("b")
	func() {
		defer func() { _ = recover() }()
		p.steps(time.Minute)
		t.Fatal("it did not come to a stop")
	}()
	if p.cluster.Node("a").Annotations[fence.AnnotationPrefix+"fence-last-stop"] == "" {
		t.Fatal("the stop was not written down first")
	}
	p.options.Backend = alive
	p.lead("c")
	p.until("NodeOutOfService a")
	if p.fake.Calls("stop") != 1 || p.fake.Status(firstID) != contabo.InstanceStatusStopped {
		t.Errorf("%d stops, server is %s", p.fake.Calls("stop"), p.fake.Status(firstID))
	}
}

type dies struct{ power.Backend }

func (dies) Stop(context.Context, fence.Server) error { panic("killed") }

func TestGivesUpLeadershipWhenContaboFails(t *testing.T) {
	p := start(t)
	p.fake.Break("retrieveInstance", fakeapi.Fault{Status: http.StatusInternalServerError})
	p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
	for steps := 0; p.gaveUp == 0; steps++ {
		if steps > 100 {
			t.Fatalf("it never gave up: %v", p.events)
		}
		p.step()
	}
	if calls := p.fake.Calls("retrieveInstance"); calls != 5 {
		t.Errorf("gave up after %d calls, want 5", calls)
	}
	if got := testutil.ToFloat64(p.options.Metrics.calls.WithLabelValues("status", "no-answer")); got != 5 {
		t.Errorf("%v failed calls are counted", got)
	}
	if !slices.Contains(p.events, "ContaboFails a") {
		t.Errorf("nobody was told: %v", p.events)
	}

	// The next copy starts with a clean count: with the old one it would give
	// up at once.
	p.fake.Break("retrieveInstance", fakeapi.Fault{})
	p.lead("c")
	p.until("NodeOutOfService a")
	if p.gaveUp != 1 {
		t.Errorf("gave up %d times", p.gaveUp)
	}
}

func TestRunEndsWhenLeadershipIsGivenUp(t *testing.T) {
	p := start(t)
	p.options.Config.Timing.GiveUpLeading = 1
	p.options.Backend = &power.Contabo{Client: p.options.Backend.(*power.Contabo).Client, Now: p.clock}
	p.fake.Break("retrieveInstance", fakeapi.Fault{Status: http.StatusInternalServerError})
	p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
	p.lead("b")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		p.c.Run(t.Context(), nil)
	}()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("it goes on")
	}
	if p.gaveUp != 1 {
		t.Errorf("gave up %d times", p.gaveUp)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	p := start(t)
	var writes []string
	p.options.Config.Enforce = false
	p.options.Client = p.cluster.Through(func(r *http.Request) error {
		if r.Method != http.MethodGet {
			writes = append(writes, r.Method+" "+r.URL.Path)
		}
		return nil
	})
	p.lead("b")
	p.cluster.Lose("a", p.clock().Add(-5*time.Minute))
	before := map[string]string{}
	for _, name := range []string{"a", "b", "c"} {
		before[name] = p.cluster.Node(name).ResourceVersion
	}
	p.steps(2 * time.Hour)
	if len(writes) != 0 || p.fake.Calls("stop") != 0 {
		t.Errorf("writes %v, %d stops", writes, p.fake.Calls("stop"))
	}
	for name, version := range before {
		if p.cluster.Node(name).ResourceVersion != version {
			t.Errorf("node %s was changed", name)
		}
	}
	if !slices.Contains(p.events, "FenceDryRun a") || p.actions() != "" {
		t.Errorf("events: %v", p.events)
	}
	if err := testutil.CollectAndCompare(p.options.Metrics, strings.NewReader(`
# HELP contabo_ccm_dry_run 1 while the controller only says what it would do.
# TYPE contabo_ccm_dry_run gauge
contabo_ccm_dry_run 1
`), "contabo_ccm_dry_run"); err != nil {
		t.Error(err)
	}
}

// A kubelet may write anything into the annotations of its own Node. The worst
// it can reach is that nothing happens and a person is told.
func TestForgedAnnotations(t *testing.T) {
	ago := func(p *play, d time.Duration) string { return p.clock().Add(-d).UTC().Format(time.RFC3339Nano) }
	record := func(p *play, instance int64) map[string]string {
		return map[string]string{
			"fence-started": ago(p, 10*time.Minute), "fence-instance": fmt.Sprint(instance), "fence-boot-id": "a-boot-1",
			"fence-first-stop": ago(p, 9*time.Minute), "fence-last-stop": ago(p, 9*time.Minute), "fence-stopped-seen": ago(p, time.Minute),
		}
	}
	for name, test := range map[string]struct {
		forge func(p *play) map[string]string
		lost  bool
		deaf  bool // the server ignores stops, so a taint would rest on the forgery
		want  string
	}{
		"healthy node claims a stop":         {func(p *play) map[string]string { return record(p, firstID) }, false, false, "FenceClosed a"},
		"healthy node claims another's stop": {func(p *play) map[string]string { return record(p, firstID+2) }, false, false, "FenceClosed a"},
		"lost node claims to have been off":  {func(p *play) map[string]string { return record(p, firstID) }, true, true, ""},
		"lost node names another server":     {func(p *play) map[string]string { return record(p, firstID+2) }, true, true, ""},
		"lost node claims a taint": {func(p *play) map[string]string {
			r := record(p, firstID)
			r["fence-tainted"] = ago(p, time.Minute)
			return r
		}, true, true, "FenceClosed a"},
		"lost node writes nonsense":            {func(*play) map[string]string { return map[string]string{"fence-started": "never"} }, true, true, ""},
		"lost node claims a fence just ended":  {func(p *play) map[string]string { return map[string]string{"fence-ended": ago(p, time.Minute)} }, true, true, ""},
		"healthy node says it is server three": {func(*play) map[string]string { return map[string]string{"instance-id": fmt.Sprint(firstID + 2)} }, false, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := start(t)
			if test.lost {
				p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
			}
			if test.deaf {
				p.fake.OnStop(firstID)
			}
			p.cluster.Change("a", func(n *corev1.Node) {
				for key, value := range test.forge(p) {
					n.Annotations[fence.AnnotationPrefix+key] = value
				}
			})
			p.steps(30 * time.Minute)
			for i := range int64(3) {
				if p.fake.Status(firstID+i) != contabo.InstanceStatusRunning {
					t.Errorf("server %d is off", firstID+i)
				}
			}
			if !test.lost && p.fake.Calls("stop") != 0 {
				t.Error("a healthy node's server was to be stopped")
			}
			for _, node := range []string{"a", "b", "c"} {
				if p.tainted(node) {
					t.Errorf("node %s is tainted although its server runs", node)
				}
			}
			if test.want != "" && !strings.HasPrefix(p.actions(), test.want) {
				t.Errorf("done %q, want %q first", p.actions(), test.want)
			}
			if test.lost && !slices.ContainsFunc(p.events, func(e string) bool {
				reason, _, _ := strings.Cut(e, " ")
				return slices.Contains(slices.Collect(maps.Values(alertEvents)), reason)
			}) {
				t.Errorf("nobody was told: %v", p.events)
			}
		})
	}
}

// The cache still shows node c as Ready after it went silent too.
func TestStaleCacheIsNotActedOn(t *testing.T) {
	p := start(t)
	p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
	old, err := liveReader{p.cluster.Interface}.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p.cluster.Silence("c", p.clock())
	p.c.cached = fixed(old)
	p.steps(10 * time.Minute)
	if p.actions() != "" || p.fake.Calls("stop") != 0 {
		t.Errorf("done: %s", p.actions())
	}
}

// The server was cordoned for longer than the usual delay and still starts when
// the cordon goes.
func TestLostNodeGetsTimeAfterACordon(t *testing.T) {
	uncordon := func(n *corev1.Node) { n.Spec.Unschedulable = false }
	cordoned := func(t *testing.T) (*play, snapshot) {
		p := start(t)
		p.cluster.Lose("a", p.clock().Add(-30*time.Minute))
		before, err := liveReader{p.cluster.Interface}.read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		p.cluster.Change("a", func(n *corev1.Node) { n.Spec.Unschedulable = true })
		return p, before
	}
	waits := func(t *testing.T, p *play) {
		t.Helper()
		lifted := p.clock()
		p.steps(4*time.Minute + 30*time.Second)
		if p.actions() != "" || p.fake.Calls("stop") != 0 {
			t.Fatalf("done right after the cordon went: %s", p.actions())
		}
		if err := testutil.CollectAndCompare(p.options.Metrics, strings.NewReader(`
# HELP contabo_ccm_not_fenced 1 while a node has been lost for the configured delay with a pod and its volume stuck on it, and its fence does not begin, by reason. Only from the copy that leads.
# TYPE contabo_ccm_not_fenced gauge
contabo_ccm_not_fenced{node="a",reason="resume-delay"} 1
`), "contabo_ccm_not_fenced"); err != nil {
			t.Error(err)
		}
		p.until("NodeOutOfService a")
		if took := p.clock().Sub(lifted); took > 7*time.Minute || p.actions() != wholeFence {
			t.Errorf("after %s: %s", took, p.actions())
		}
	}
	t.Run("without a cache", func(t *testing.T) {
		p, _ := cordoned(t)
		p.steps(10 * time.Minute)
		p.cluster.Change("a", uncordon)
		waits(t, p)
	})
	t.Run("with a cache that is up to date", func(t *testing.T) {
		p, _ := cordoned(t)
		p.c.cached = liveReader{p.cluster.Interface}
		p.steps(10 * time.Minute)
		p.cluster.Change("a", uncordon)
		waits(t, p)
	})
	// While the cache's connection hangs, only the reading before an action shows
	// the cordon, and the cache must not end it.
	t.Run("with a cache from before the cordon", func(t *testing.T) {
		p, before := cordoned(t)
		p.c.cached = fixed(before)
		p.steps(4 * time.Minute)
		p.cluster.Change("a", uncordon)
		waits(t, p)
	})
	// The fence is open and has stopped nothing yet. The cache shows a cordon that is
	// gone on the API server.
	t.Run("with a cache that still shows the cordon", func(t *testing.T) {
		p := start(t)
		p.cluster.Lose("a", p.clock().Add(-30*time.Minute))
		p.until("FenceOpened a")
		p.cluster.Change("a", func(n *corev1.Node) { n.Spec.Unschedulable = true })
		during, err := liveReader{p.cluster.Interface}.read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		p.cluster.Change("a", uncordon)
		lifted := p.clock()
		p.c.cached = fixed(during)
		p.step()
		p.c.cached = liveReader{p.cluster.Interface}
		p.until("ServerStopped a")
		if after := p.clock().Sub(lifted); after < 5*time.Minute || after > 6*time.Minute {
			t.Errorf("stopped %s after the cordon went: %s", after, p.actions())
		}
	})
	t.Run("and is left alone when it is back in that time", func(t *testing.T) {
		p, _ := cordoned(t)
		p.steps(10 * time.Minute)
		p.cluster.Change("a", uncordon)
		p.steps(3 * time.Minute)
		p.cluster.Return("a", p.clock(), true)
		p.steps(time.Hour)
		if p.actions() != "" || p.fake.Calls("stop") != 0 {
			t.Errorf("done: %s", p.actions())
		}
	})
}

type fixed snapshot

func (f fixed) read(context.Context) (snapshot, error) { return snapshot(f), nil }

func TestTranslation(t *testing.T) {
	p := start(t)
	p.cluster.Silence("a", p.clock())
	look := func(client kubernetes.Interface) fence.Node {
		seen, err := liveReader{client}.read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range seen.fenceNodes() {
			if n.Name == "a" {
				return n
			}
		}
		t.Fatal("node a is missing")
		return fence.Node{}
	}
	if n := look(p.cluster); n.Ready != fence.ReadyUnknown || !n.ReadySince.Equal(p.clock()) || n.BootID != "a-boot-1" || n.Cordoned || n.OutOfService {
		t.Errorf("got %+v", n)
	}

	ctx := t.Context()
	end := func(pod string) {
		if err := p.cluster.CoreV1().Pods("default").Delete(ctx, pod, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	p.cluster.Pod("without-volume", "a", false)
	end("without-volume")
	p.cluster.Pod("not-ending", "a", true)
	p.cluster.Pod("elsewhere", "c", true)
	end("elsewhere")
	if look(p.cluster).TerminatingPod {
		t.Error("a pod without a volume, one that does not end or one elsewhere counts as stuck")
	}
	end("not-ending")
	if !look(p.cluster).TerminatingPod {
		t.Error("the stuck pod is not seen")
	}

	p.cluster.Attach("elsewhere", "c")
	if look(p.cluster).VolumeAttachment {
		t.Error("a volume elsewhere counts")
	}
	p.cluster.Attach("here", "a")
	if !look(p.cluster).VolumeAttachment {
		t.Error("the volume is not seen")
	}

	p.cluster.Change("a", func(n *corev1.Node) {
		n.Spec.Unschedulable = true
		n.Spec.Taints = []corev1.Taint{{Key: fence.TaintKey, Value: "by-hand", Effect: corev1.TaintEffectNoSchedule}}
	})
	if n := look(p.cluster); !n.Cordoned || !n.OutOfService {
		t.Errorf("got %+v", n)
	}
}

// Somebody adds a taint with the same key and another value during a fence.
// Only the controller's own is removed.
func TestSomebodyElsesTaintStays(t *testing.T) {
	theirs := corev1.Taint{Key: fence.TaintKey, Value: "by-hand", Effect: corev1.TaintEffectNoSchedule}
	if got := withoutOurs([]corev1.Taint{ourTaint, theirs}); len(got) != 1 || got[0] != theirs {
		t.Errorf("left: %v", got)
	}
}

// The real loop: caches, watches and the real clock.
func TestWatchReactsToChanges(t *testing.T) {
	p := start(t)
	seen := make(chan string, 100)
	p.options.Events = recorder(seen)
	p.options.Now = time.Now
	p.options.Metrics = NewMetrics(false, nil)
	p.options.Backend = &power.Contabo{Client: p.options.Backend.(*power.Contabo).Client}
	p.lead("b")
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error)
	go func() { ended <- p.c.Watch(ctx) }()

	time.Sleep(3 * time.Second) // it now waits for a minute, unless something changes
	p.cluster.Lose("a", time.Now().Add(-11*time.Minute))
	timeout := time.After(30 * time.Second)
	for event := ""; event != "FenceOpened a"; {
		select {
		case event = <-seen:
		case <-timeout:
			t.Fatal("the lost node was not noticed")
		}
	}
	stop()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

type recorder chan string

func (r recorder) Event(object runtime.Object, _, reason, _ string) {
	r <- reason + " " + object.(*corev1.ObjectReference).Name
}
func (r recorder) Eventf(object runtime.Object, kind, reason, _ string, _ ...any) {
	r.Event(object, kind, reason, "")
}
func (r recorder) AnnotatedEventf(object runtime.Object, _ map[string]string, kind, reason, _ string, _ ...any) {
	r.Event(object, kind, reason, "")
}

func TestUnchangedRefusalIsToldEveryHalfHour(t *testing.T) {
	p := start(t)
	p.cluster.Lose("a", p.clock().Add(-11*time.Minute))
	p.cluster.Change("a", func(n *corev1.Node) { n.Spec.Unschedulable = true })
	p.steps(95 * time.Minute)
	if got := strings.Join(p.events, ", "); got != "NotFenced a, NotFenced a, NotFenced a, NotFenced a" {
		t.Errorf("events: %s\n%s", got, strings.Join(p.texts, "\n"))
	}
	p.events = nil
	p.cluster.Change("a", func(n *corev1.Node) { n.Spec.Unschedulable = false })
	p.steps(time.Minute)
	if len(p.events) == 0 {
		t.Error("the change was not told")
	}
}

func TestAlertsAreHeld(t *testing.T) {
	now := time.Now()
	m := NewMetrics(false, func() time.Time { return now })
	count := func(name string) int {
		n, err := testutil.GatherAndCount(gatherer(m), name)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	phases := map[string]fence.Phase{"a": fence.PhaseStopping}
	alert := fence.Decision{Alerts: []fence.Alert{{Kind: fence.AlertHeld, Node: "a"}}}

	m.see(phases, alert, now)
	if count("contabo_ccm_alert") != 0 || count("contabo_ccm_fence_state") != 0 || count("contabo_ccm_leading") != 1 {
		t.Error("a copy that does not lead speaks about nodes")
	}
	m.lead(fence.Config{Enforce: true})
	m.see(phases, alert, now)
	now = now.Add(time.Minute)
	m.see(phases, fence.Decision{}, now)
	if count("contabo_ccm_alert") != 1 {
		t.Error("the alert vanished with one decision")
	}
	if got := count("contabo_ccm_fence_state"); got != len(fence.Phases) {
		t.Errorf("%d states", got)
	}
	now = now.Add(time.Minute)
	if count("contabo_ccm_alert") != 0 {
		t.Error("the alert stays although nothing is wrong any more")
	}
	m.stopLeading()
	if count("contabo_ccm_fence_state") != 0 {
		t.Error("the state stays after leadership was given up")
	}
}

func TestNotFencedMetric(t *testing.T) {
	for name, end := range map[string]func(p *play){
		"the node is Ready again": func(p *play) { p.cluster.Return("a", p.clock(), false) },
		"the cordon goes and it is fenced": func(p *play) {
			p.cluster.Change("a", func(n *corev1.Node) { n.Spec.Unschedulable = false })
			p.until("NodeOutOfService a")
		},
		"the node is deleted": func(p *play) {
			if err := p.cluster.CoreV1().Nodes().Delete(t.Context(), "a", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := start(t)
			want := func(when, lines string) {
				t.Helper()
				if lines != "" {
					lines = `
# HELP contabo_ccm_not_fenced 1 while a node has been lost for the configured delay with a pod and its volume stuck on it, and its fence does not begin, by reason. Only from the copy that leads.
# TYPE contabo_ccm_not_fenced gauge
` + lines + "\n"
				}
				if err := testutil.CollectAndCompare(p.options.Metrics, strings.NewReader(lines), "contabo_ccm_not_fenced"); err != nil {
					t.Fatalf("%s: %v", when, err)
				}
			}
			p.cluster.Change("a", func(n *corev1.Node) { n.Spec.Unschedulable = true })
			p.step()
			want("cordoned and healthy", "")
			p.cluster.Lose("a", p.clock())
			p.steps(9 * time.Minute)
			want("before the delay is over", "")
			p.steps(2 * time.Minute)
			// An alert that waits starts anew with every gap.
			for range 40 {
				p.step()
				want("lost and cordoned", `contabo_ccm_not_fenced{node="a",reason="cordoned"} 1`)
			}
			end(p)
			p.step()
			want("afterwards", "")
		})
	}
}

func gatherer(m *Metrics) prometheus.Gatherer {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(m)
	return registry
}

func TestStuckLoopIsUnhealthy(t *testing.T) {
	p := start(t)
	p.step()
	if err := p.c.Check(); err != nil {
		t.Error(err)
	}
	p.pass(6 * time.Minute)
	if p.c.Check() == nil {
		t.Error("a loop without a step for six minutes is healthy")
	}
}
