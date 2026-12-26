package app_test

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/kubetest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// These tests start the finished program, several copies of it, against a real
// API server and the stand-in for Contabo, with no more rights than the chart
// gives it.

func TestMain(m *testing.M) { kubetest.Main(m) }

var build = sync.OnceValues(func() (string, error) {
	path := filepath.Join("..", "..", "build", "test", chartName)
	// The same settings as in the Dockerfile.
	flags := "-X k8s.io/component-base/version.gitVersion=" + testVersion + " -X k8s.io/component-base/version.gitCommit=" + testCommit
	output, err := exec.Command("go", "build", "-ldflags", flags, "-o", path, "../../cmd/contabo-cloud-controller-manager").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, output)
	}
	return path, nil
})

const (
	firstID     = 203456781
	testVersion = "v9.8.7"
	testCommit  = "0123abc"
)

// standIn is a Contabo with the servers of the nodes a, b and c, whose stops
// work at once.
func standIn(t *testing.T) (*fakeapi.Server, string) {
	fake, err := fakeapi.New(fakeapi.Options{Report: func(problem string) { t.Error(problem) }})
	if err != nil {
		t.Fatal(err)
	}
	for i := range int64(3) {
		fake.AddInstance(firstID+i, fmt.Sprintf("192.0.2.%d", i+1))
		fake.OnStop(firstID+i, fakeapi.Step{Status: contabo.InstanceStatusStopped})
	}
	web := httptest.NewServer(fake)
	t.Cleanup(web.Close)
	return fake, web.URL
}

func write(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func configuration(url, more string) string {
	return fmt.Sprintf(`
dryRun: false
nodes:
  - {name: a, instanceId: %d, address: 192.0.2.1}
  - {name: b, instanceId: %d, address: 192.0.2.2}
  - {name: c, instanceId: %d, address: 192.0.2.3}
contabo: {apiURL: %s, loginURL: %s%s, callTimeout: 3s}
%s
`, firstID, firstID+1, firstID+2, url, url, fakeapi.TokenPath, more)
}

func login(t *testing.T) string { return loginOf(t, fakeapi.APIUser, fakeapi.APIPassword) }

func firewallLogin(t *testing.T) string {
	return loginOf(t, fakeapi.FirewallUser, fakeapi.FirewallPassword)
}

func loginOf(t *testing.T, user, password string) string {
	dir := t.TempDir()
	for name, value := range map[string]string{
		power.FileClientID: fakeapi.ClientID, power.FileClientSecret: fakeapi.ClientSecret,
		power.FileAPIUser: user, power.FileAPIPassword: password,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// program is one running copy.
type program struct {
	t    *testing.T
	cmd  *exec.Cmd
	url  string
	logs *buffer
	done chan struct{}
}

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buffer) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// Leadership changes hands within seconds instead of a minute.
var quick = []string{"--leader-elect-lease-duration=8s", "--leader-elect-renew-deadline=3s", "--leader-elect-retry-period=1s"}

func run(t *testing.T, kubeconfig, node, config string, more ...string) *program {
	t.Helper()
	path, err := build()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	args := append([]string{
		"--kubeconfig=" + kubeconfig, "--node-name=" + node, "--cloud-config=" + write(t, "config.yaml", config),
		"--contabo-credentials-dir=" + login(t), "--bind-address=127.0.0.1", fmt.Sprintf("--secure-port=%d", port),
		"--leader-elect-resource-name=" + chartName, "--v=2",
		"--authentication-skip-lookup=true", "--authorization-always-allow-paths=/healthz,/metrics",
	}, quick...)
	p := &program{t: t, url: fmt.Sprintf("https://127.0.0.1:%d", port), logs: &buffer{}, done: make(chan struct{})}
	p.cmd = exec.Command(path, append(args, more...)...)
	p.cmd.Stdout, p.cmd.Stderr = p.logs, p.logs
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = p.cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		p.kill()
		if t.Failed() {
			t.Logf("copy on %s:\n%s", node, p.logs)
		}
	})
	return p
}

// kill leaves the program no moment to tidy up, like a power cut.
func (p *program) kill() { _ = p.cmd.Process.Kill(); <-p.done }

func (p *program) metrics() string {
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer client.CloseIdleConnections()
	answer, err := client.Get(p.url + "/metrics")
	if err != nil {
		return ""
	}
	defer func() { _ = answer.Body.Close() }()
	text, _ := io.ReadAll(answer.Body)
	return string(text)
}

func (p *program) leads() bool { return strings.Contains(p.metrics(), "\ncontabo_ccm_leading 1") }
func (p *program) up() bool    { return strings.Contains(p.metrics(), "\ncontabo_ccm_leading ") }

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if is() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// tainted is about node a, the only one these tests lose.
func tainted(c *kubetest.Cluster) bool {
	return slices.ContainsFunc(c.Node("a").Spec.Taints, func(t corev1.Taint) bool { return t.Key == fence.TaintKey })
}

const short = "timing: {confirmGap: 1s, returnReady: 1s}"

// The leader is killed right after it stopped the server. The other copy ends
// the fence and takes the node back later.
func TestFenceSurvivesTheLeader(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	fake, url := standIn(t)
	kubeconfig := withChartRights(t, cluster)
	copies := []*program{run(t, kubeconfig, "b", configuration(url, short))}
	eventually(t, "a leader", copies[0].leads)
	copies = append(copies, run(t, kubeconfig, "c", configuration(url, short)))
	eventually(t, "the second copy", copies[1].up)
	if copies[1].leads() {
		t.Fatal("both copies lead")
	}

	cluster.Lose("a", time.Now().Add(-11*time.Minute))
	eventually(t, "a stop", func() bool { return fake.Calls("stop") > 0 })
	copies[0].kill()
	if tainted(cluster) {
		t.Fatal("too late: the first copy has already set the taint")
	}
	eventually(t, "the taint", func() bool { return tainted(cluster) })
	if !copies[1].leads() || fake.Status(firstID) != contabo.InstanceStatusStopped ||
		fake.Status(firstID+1) != contabo.InstanceStatusRunning || fake.Status(firstID+2) != contabo.InstanceStatusRunning {
		t.Error("not only server a is off, or the second copy does not lead")
	}
	cluster.Release("a")
	fake.Pass(firstID, fakeapi.Step{Status: contabo.InstanceStatusRunning})
	cluster.Return("a", time.Now().Add(-time.Minute), true)
	eventually(t, "the taint is taken away", func() bool { return !tainted(cluster) })

	events, err := cluster.CoreV1().Events("default").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	texts := copies[0].logs.String() + copies[1].logs.String() + copies[1].metrics()
	reasons := map[string]bool{}
	for _, e := range events.Items {
		if e.InvolvedObject.Kind == "Node" && e.InvolvedObject.Name == "a" {
			reasons[e.Reason] = true
		}
		texts += e.Message
	}
	for _, reason := range []string{"FenceOpened", "NodeOutOfService", "NodeBackInService"} {
		if !reasons[reason] {
			t.Errorf("there is no event %s: %v", reason, reasons)
		}
	}
	for _, secret := range []string{fakeapi.ClientSecret, fakeapi.APIUser, fakeapi.APIPassword, "fake-token"} {
		if strings.Contains(texts, secret) {
			t.Errorf("%q is in logs, metrics or events", secret)
		}
	}
	if refused := regexp.MustCompile(`.*( is forbidden|Unauthorized).*`).FindString(texts); refused != "" {
		t.Errorf("the chart's rights do not suffice: %s", refused)
	}
}

// Contabo cannot be reached from the first copy. It gives up, is restarted at
// once as Kubernetes would do, and leaves the lease to the other one.
func TestLeadershipMovesWhenContaboFails(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	fake, url := standIn(t)
	broken, brokenURL := standIn(t)
	broken.Break("retrieveInstance", fakeapi.Fault{Status: http.StatusInternalServerError})
	kubeconfig := withChartRights(t, cluster)

	const once = "timing: {confirmGap: 1s, giveUpLeadingAfter: 1}"
	first := run(t, kubeconfig, "b", configuration(brokenURL, once))
	eventually(t, "a leader", first.leads)
	second := run(t, kubeconfig, "c", configuration(url, once))
	eventually(t, "the second copy", second.up)
	cluster.Lose("a", time.Now().Add(-11*time.Minute))

	<-first.done
	if code := first.cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(first.logs.String(), "Giving up leadership") {
		t.Fatalf("the first copy ended with %d", code)
	}
	restarted := run(t, kubeconfig, "b", configuration(brokenURL, once))
	eventually(t, "the taint", func() bool { return tainted(cluster) })
	if !second.leads() || fake.Calls("stop") == 0 || broken.Calls("stop") != 0 {
		t.Error("the second copy did not do it")
	}
	if !strings.Contains(restarted.logs.String(), "lets another copy go first") {
		t.Error("the restarted copy did not wait")
	}
}

// A login Contabo turns down is known before any node is lost, on both copies, and
// changes nothing about who leads although one failed call is enough to give up.
func TestWrongLoginIsKnownBeforeItMatters(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	fake, url := standIn(t)
	fake.Break("login", fakeapi.Fault{Status: http.StatusUnauthorized})
	kubeconfig := withChartRights(t, cluster)
	config := configuration(url, "timing: {giveUpLeadingAfter: 1}")
	first := run(t, kubeconfig, "b", config)
	eventually(t, "a leader", first.leads)
	second := run(t, kubeconfig, "c", config)
	for _, p := range []*program{first, second} {
		for _, node := range []string{"a", "b", "c"} {
			eventually(t, "a refused check of "+node, func() bool {
				return strings.Contains(p.metrics(), fmt.Sprintf("\ncontabo_ccm_server_check{node=%q,result=\"refused\"} 1", node))
			})
		}
	}
	time.Sleep(10 * time.Second) // longer than the lease
	if !first.leads() || !second.up() || second.leads() {
		t.Error("the failed checks changed who leads")
	}
	if fake.Calls("stop") != 0 {
		t.Error("a server was stopped")
	}
}

const withFirewall = "firewall: {enabled: true, dryRun: false, clusterName: test, closeDelay: 5s, allow: [{protocol: tcp, ports: 443}]}"

// accepted lists the ports the controller's own firewall opens.
func accepted(fake *fakeapi.Server) string {
	for _, f := range fake.Firewalls() {
		if f.Name != "contabo-ccm-test" {
			continue
		}
		var open []string
		for _, r := range f.Rules.Inbound {
			if r.Action == contabo.FirewallRuleResponseActionAccept {
				open = append(open, r.DestPorts...)
			}
		}
		return fmt.Sprintf("%v on %d servers", open, len(f.Instances))
	}
	return ""
}

func TestPortsAreOpenedForServices(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	fake, url := standIn(t)
	theirs := fake.AddFirewall("by-hand", "by hand", []contabo.FirewallRuleRequest{fakeapi.Rule("tcp", []string{"6443"}, "198.51.100.1/32")}, firstID, firstID+1, firstID+2)
	kubeconfig := withChartRights(t, cluster)
	p := run(t, kubeconfig, "b", configuration(url, withFirewall), "--contabo-firewall-credentials-dir="+firewallLogin(t))
	eventually(t, "a leader", p.leads)

	cluster.Service("shop", map[string]string{firewall.Annotation: "true"}, nil, 443, 6443)
	eventually(t, "443 is open", func() bool { return accepted(fake) == "[443] on 3 servers" })
	eventually(t, "the metric of the refused port", func() bool {
		return strings.Contains(p.metrics(), `contabo_ccm_firewall_refused{namespace="default",port="6443",protocol="TCP",reason="not-allowed",service="shop"} 1`)
	})
	eventually(t, "the event about the refused port", func() bool {
		events, err := cluster.CoreV1().Events("default").List(t.Context(), metav1.ListOptions{FieldSelector: "involvedObject.kind=Service,involvedObject.name=shop,reason=FirewallPortRefused"})
		return err == nil && len(events.Items) > 0
	})
	if !strings.Contains(p.metrics(), "\ncontabo_ccm_firewall_config_error 0") {
		t.Error("the metric reports a mistake in a correct section")
	}
	cluster.DeleteService("shop")
	eventually(t, "443 is closed", func() bool { return accepted(fake) == "[] on 3 servers" })

	for _, f := range fake.Firewalls() {
		if f.FirewallId == theirs && (len(f.Rules.Inbound) != 2 || len(f.Instances) != 3 || f.Description != "by hand") {
			t.Errorf("somebody else's firewall was changed: %+v", f)
		}
	}
	texts := p.logs.String() + p.metrics()
	for _, secret := range []string{fakeapi.ClientSecret, fakeapi.FirewallUser, fakeapi.FirewallPassword, "fake-firewall-token"} {
		if strings.Contains(texts, secret) {
			t.Errorf("%q is in logs or metrics", secret)
		}
	}
	if refused := regexp.MustCompile(`.*( is forbidden|Unauthorized).*`).FindString(texts); refused != "" {
		t.Errorf("the chart's rights do not suffice: %s", refused)
	}
}

// Whatever is wrong with the firewall part, a lost node is fenced, the copy stays
// healthy and goes on leading.
func TestFenceWhileTheFirewallPartIsBroken(t *testing.T) {
	for name, test := range map[string]struct {
		upset func(fake *fakeapi.Server)
		login func(t *testing.T) string
		shows string // the problem in the metrics; empty leaves the part off, to compare with
	}{
		"off":          {func(*fakeapi.Server) {}, firewallLogin, ""},
		"login hangs":  {func(f *fakeapi.Server) { f.Break("loginFirewall", fakeapi.Fault{Delay: time.Hour}) }, firewallLogin, "contabo"},
		"list hangs":   {func(f *fakeapi.Server) { f.Break("retrieveFirewallList", fakeapi.Fault{Delay: time.Hour}) }, firewallLogin, "contabo"},
		"rate limited": {func(f *fakeapi.Server) { f.Break("retrieveFirewallList", fakeapi.Fault{Status: 429, RetryAfter: "30"}) }, firewallLogin, "contabo"},
		"no login":     {func(*fakeapi.Server) {}, func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") }, "login"},
		"wrong login":  {func(*fakeapi.Server) {}, func(t *testing.T) string { return loginOf(t, "nobody", "nothing") }, "login"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := kubetest.New(t, time.Now(), "a", "b", "c")
			fake, url := standIn(t)
			test.upset(fake)
			kubeconfig := withChartRights(t, cluster)
			cluster.Service("shop", map[string]string{firewall.Annotation: "true"}, nil, 443)
			config := configuration(url, short+"\n"+withFirewall)
			if test.shows == "" {
				config = configuration(url, short)
			}
			p := run(t, kubeconfig, "b", config, "--contabo-firewall-credentials-dir="+test.login(t))
			eventually(t, "a leader", p.leads)
			eventually(t, "the problem is reported", func() bool {
				return test.shows == "" || strings.Contains(p.metrics(), fmt.Sprintf("contabo_ccm_firewall_problem{reason=%q} 1", test.shows))
			})
			cluster.Lose("a", time.Now().Add(-11*time.Minute))
			lost := time.Now()
			eventually(t, "the taint", func() bool { return tainted(cluster) })
			t.Logf("tainted %.1f seconds after the loss", time.Since(lost).Seconds())
			if !p.leads() || fake.Status(firstID) != contabo.InstanceStatusStopped || accepted(fake) != "" {
				t.Error("it does not lead, the server is not off, or a port was opened")
			}
		})
	}
}

// A mistake in the firewall section switches off that part alone, although the section
// says that it is on and no dry run.
func TestFenceWithABrokenFirewallSection(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	fake, url := standIn(t)
	fake.AddFirewall("by-hand", "by hand", nil, firstID, firstID+1, firstID+2)
	kubeconfig := withChartRights(t, cluster)
	cluster.Service("shop", map[string]string{firewall.Annotation: "true"}, nil, 443)
	broken := strings.Replace(withFirewall, "closeDelay: 5s", "closeDelay: 300", 1)
	p := run(t, kubeconfig, "b", configuration(url, short+"\n"+broken), "--contabo-firewall-credentials-dir="+firewallLogin(t))
	eventually(t, "a leader", p.leads)
	if !strings.Contains(p.metrics(), "\ncontabo_ccm_firewall_config_error 1") {
		t.Error("the metric does not report the mistake")
	}
	cluster.Lose("a", time.Now().Add(-11*time.Minute))
	eventually(t, "the taint", func() bool { return tainted(cluster) })
	if !p.leads() || fake.Status(firstID) != contabo.InstanceStatusStopped {
		t.Error("it does not lead, or the server is not off")
	}
	if fake.Calls("loginFirewall") != 0 || len(fake.Firewalls()) != 1 {
		t.Error("the firewall part did something")
	}
	if !regexp.MustCompile(`(?m)^E.*Needs attention.*firewall\.closeDelay`).MatchString(p.logs.String()) {
		t.Error("no error in the log names the entry")
	}
}

// The other controllers of the framework are off, and harmless when somebody
// switches them on: no Node is changed or deleted.
func TestNothingButFencing(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	_, url := standIn(t)
	kubeconfig := withChartRights(t, cluster)
	cluster.Silence("a", time.Now().Add(-time.Hour))
	cluster.Change("b", func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "node.cloudprovider.kubernetes.io/uninitialized", Value: "true", Effect: corev1.TaintEffectNoSchedule})
	})
	before := map[string]string{}
	for _, name := range []string{"a", "b", "c"} {
		before[name] = cluster.Node(name).ResourceVersion
	}
	unchanged := func() {
		t.Helper()
		time.Sleep(7 * time.Second) // node lifecycle looks every five
		for name, version := range before {
			if cluster.Node(name).ResourceVersion != version {
				t.Errorf("node %s was changed", name)
			}
		}
	}

	usual := run(t, kubeconfig, "b", configuration(url, ""))
	eventually(t, "a leader", usual.leads)
	unchanged()
	standard := []string{"cloud-node-controller", "cloud-node-lifecycle-controller", "service-lb-controller", "node-route-controller"}
	for _, name := range standard {
		if !strings.Contains(usual.logs.String(), fmt.Sprintf("%q is disabled", name)) {
			t.Errorf("%s is not off", name)
		}
	}
	usual.kill()

	all := run(t, kubeconfig, "b", configuration(url, ""), "--controllers=*,"+strings.Join(standard, ","))
	eventually(t, "a leader", all.leads)
	unchanged()
	for _, name := range standard {
		if !strings.Contains(all.logs.String(), fmt.Sprintf("Skipping %q", name)) {
			t.Errorf("%s runs", name)
		}
	}
}

// kubernetes_build_info is what Prometheus' usual alert KubeVersionMismatch compares
// among all programs, and this one does not have Kubernetes' version.
func TestVersionIsNotTakenForKubernetes(t *testing.T) {
	kubetest.New(t, time.Now(), "a", "b", "c")
	_, url := standIn(t)
	p := run(t, kubetest.Kubeconfig(t, "nobody"), "b", configuration(url, ""))
	eventually(t, "metrics", p.up)
	metrics := p.metrics()
	if strings.Contains(metrics, "kubernetes_build_info") {
		t.Error("kubernetes_build_info is exported")
	}
	want := fmt.Sprintf("\ncontabo_ccm_build_info{commit=%q,go_version=%q,version=%q} 1\n", testCommit, runtime.Version(), testVersion)
	if !strings.Contains(metrics, want) {
		t.Errorf("missing:%s", want)
	}
}

func TestRefusesToStart(t *testing.T) {
	kubeconfig := kubetest.Kubeconfig(t, "nobody")
	good := configuration("http://127.0.0.1:1", "")
	for name, test := range map[string]struct {
		node, config string
		more         []string
		want         string
	}{
		"no node name":      {"", good, nil, "NODE_NAME are empty"},
		"no file":           {"b", good, []string{"--cloud-config="}, "--cloud-config is missing"},
		"no nodes":          {"b", "dryRun: false", nil, "nodes is empty"},
		"two copies acting": {"b", good, []string{"--leader-elect-lease-duration=6s"}, "two copies could act at once"},
	} {
		t.Run(name, func(t *testing.T) {
			p := run(t, kubeconfig, test.node, test.config, test.more...)
			select {
			case <-p.done:
			case <-time.After(30 * time.Second):
				t.Fatal("it runs")
			}
			if p.cmd.ProcessState.ExitCode() != 1 || !strings.Contains(p.logs.String(), test.want) {
				t.Errorf("ended with %d, want the text %q", p.cmd.ProcessState.ExitCode(), test.want)
			}
		})
	}
}
