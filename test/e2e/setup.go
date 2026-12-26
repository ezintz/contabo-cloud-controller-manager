package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/controller"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

const (
	clusterName = "ccm-e2e"
	// A network of its own, because only one with a known range lets a node keep
	// its address over a restart.
	network       = "ccm-e2e"
	networkRange  = "172.31.250.0/24"
	namespace     = "e2e"
	system        = "kube-system"
	image         = controller.Name + ":e2e"
	insideImage   = "contabo-ccm-e2e-inside:e2e"
	kindVersion   = "v0.33.0"
	kindNodeImage = "kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"
	// What kind puts before several API servers, in this version of it.
	kindBalancerImage = "docker.io/envoyproxy/envoy:v1.36.2"
	firstID           = 203456781
)

// timing is what the program is configured with. The shortest delay it takes is a
// minute; the usual ten would only make every case longer.
const timing = `  delay: 1m
  confirmGap: 15s
  repeatStop: 30s
  stopAlert: 1m
  returnReady: 30s
  cooldown: 10s
  resumeDelay: 1m
  giveUpLeadingAfter: 3
`

// etcd does not wait for the disk, which three members would otherwise keep busy
// all the time and which on a shared computer can take seconds. Nothing is lost by
// that here: what a killed container wrote is still in the kernel's cache.
const etcdWithoutSync = `kubeadmConfigPatches:
  - |
    kind: ClusterConfiguration
    etcd: {local: {extraArgs: [{name: unsafe-no-fsync, value: "true"}]}}
`

//go:embed cluster.yaml
var manifests string

type test struct {
	repository string
	work       string // removed at the end
	keep       bool

	client   kubernetes.Interface
	observer *observer
	contabo  *contaboHost
	servers  []*server
	facts    []string // about the set-up, for the result

	dryRun  *bool
	seconds int
	pulled  []string // images that were not there before
	cases   []*result
}

func (e *test) kubeconfig() string { return filepath.Join(e.work, "kubeconfig") }

// tool runs a program of this computer in the repository. No tool may fall back to
// another cluster than the test's.
func (e *test) tool(ctx context.Context, input string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = e.repository
	cmd.Env = append(os.Environ(), "KUBECONFIG="+e.kubeconfig(), "KIND_EXPERIMENTAL_DOCKER_NETWORK="+network, "KIND_EXPERIMENTAL_PROVIDER=docker")
	cmd.Stdin = strings.NewReader(input)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	// A program it started may outlive it and keep the output open.
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w:\n%s", name, strings.Join(args, " "), err, output.String())
	}
	return nil
}

func (e *test) kind(ctx context.Context, args ...string) error {
	path := filepath.Join(e.work, "bin", "kind")
	// Not `go run`, which would leave kind running when the test is ended.
	if !exists(path) {
		if err := e.tool(ctx, "", "env", "GOBIN="+filepath.Dir(path), "go", "install", "sigs.k8s.io/kind@"+kindVersion); err != nil {
			return err
		}
	}
	return e.tool(ctx, "", path, args...)
}

func imageThere(ctx context.Context, name string) bool {
	_, err := docker(ctx, "image", "inspect", name)
	return err == nil
}

func (e *test) setUp(ctx context.Context) error {
	for _, dir := range []string{"volumes", "attached", "confirmed"} {
		if err := os.MkdirAll(filepath.Join(e.work, "shared", dir), 0o777); err != nil {
			return err
		}
	}
	for _, name := range []string{kindNodeImage, kindBalancerImage} {
		if !imageThere(ctx, name) {
			e.pulled = append(e.pulled, name)
		}
	}
	// Only an aborted run leaves these behind.
	if err := e.tearDownCluster(ctx); err != nil {
		return err
	}

	log.Print("building the images")
	if err := e.tool(ctx, "", "docker", "build", "--tag", image, "."); err != nil {
		return err
	}
	arch, err := docker(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return err
	}
	inside := filepath.Join(e.work, "image")
	if err := e.tool(ctx, "", "env", "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch, "go", "build", "-o", filepath.Join(inside, "inside"), "./test/e2e/inside"); err != nil {
		return err
	}
	if err := e.tool(ctx, "", "docker", "build", "--tag", insideImage, "--file", "test/e2e/inside/Dockerfile", inside); err != nil {
		return err
	}

	log.Print("creating the cluster")
	if _, err := docker(ctx, "network", "create", "--subnet", networkRange, network); err != nil {
		return err
	}
	var config strings.Builder
	config.WriteString("kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnetworking: {ipFamily: ipv4}\n" + etcdWithoutSync + "nodes:\n")
	for range 3 {
		fmt.Fprintf(&config, "  - role: control-plane\n    image: %s\n    extraMounts: [{hostPath: %q, containerPath: /ccm-e2e}]\n", kindNodeImage, filepath.Join(e.work, "shared"))
	}
	configFile := filepath.Join(e.work, "kind.yaml")
	if err := os.WriteFile(configFile, []byte(config.String()), 0o600); err != nil {
		return err
	}
	if err := e.kind(ctx, "create", "cluster", "--name", clusterName, "--config", configFile, "--kubeconfig", e.kubeconfig(), "--wait", "5m"); err != nil {
		return err
	}
	if err := e.kind(ctx, "load", "docker-image", "--name", clusterName, image, insideImage); err != nil {
		return err
	}
	rest, err := clientcmd.BuildConfigFromFlags("", e.kubeconfig())
	if err != nil {
		return err
	}
	rest.QPS, rest.Burst = 50, 100
	if e.client, err = kubernetes.NewForConfig(rest); err != nil {
		return err
	}
	return e.findServers(ctx)
}

func (e *test) findServers(ctx context.Context) error {
	nodes, err := e.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	bootIDs := map[string]bool{}
	for i, n := range nodes.Items {
		s := &server{name: n.Name, id: firstID + int64(i)}
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				s.address = a.Address
			}
		}
		e.servers = append(e.servers, s)
		bootIDs[n.Status.NodeInfo.BootID] = true
	}
	if len(e.servers) != 3 {
		return fmt.Errorf("the cluster has %d nodes", len(e.servers))
	}
	info := nodes.Items[0].Status.NodeInfo
	ahead, err := e.servers[0].clockAhead(ctx)
	if err != nil {
		return err
	}
	e.facts = append(e.facts,
		fmt.Sprintf("Kubernetes %s, kernel %s, %s; three control plane nodes that also run workloads; etcd does not wait for the disk", info.KubeletVersion, info.KernelVersion, info.Architecture),
		fmt.Sprintf("the three nodes report %d different boot id(s)", len(bootIDs)),
		fmt.Sprintf("the clock in the containers is %s ahead of this computer's", ahead.Round(time.Millisecond)))

	// How a container reaches this computer: Docker for desktops has a name for it,
	// elsewhere it is the network's gateway.
	host, listen := "", "127.0.0.1:0"
	if text, err := e.servers[0].do(ctx, "getent ahostsv4 host.docker.internal"); err == nil {
		host, _, _ = strings.Cut(text, " ")
	}
	if host == "" {
		if host, err = docker(ctx, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", network); err != nil {
			return err
		}
		listen = host + ":0"
	}
	if e.contabo, err = newContabo(ctx, listen, e.servers); err != nil {
		return err
	}
	_, port, _ := strings.Cut(e.contabo.address, ":")
	e.facts = append(e.facts, "the stand-in for Contabo runs on this computer; the pods reach it as "+host)
	url := "http://" + host + ":" + port
	if text, err := e.servers[0].do(ctx, "curl -s -o /dev/null -w '%{http_code}' "+url+"/v1/compute/instances"); err != nil || text != "401" {
		return fmt.Errorf("the nodes cannot reach the stand-in at %s: %q, %w", url, text, err)
	}

	values := map[string]any{
		"image":             map[string]any{"repository": controller.Name, "tag": "e2e", "pullPolicy": "Never"},
		"credentialsSecret": "contabo-login",
		"contabo":           map[string]any{"apiURL": url, "loginURL": url + fakeapi.TokenPath, "checkEvery": "1m"},
	}
	var listed []map[string]any
	for _, s := range e.servers {
		listed = append(listed, map[string]any{"name": s.name, "instanceId": s.id, "address": s.address})
	}
	values["nodes"] = listed
	text, err := json.Marshal(values)
	if err != nil {
		return err
	}
	if err := os.WriteFile(e.valuesFile(), text, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(e.valuesFile()+".timing", []byte("timing:\n"+timing), 0o600); err != nil {
		return err
	}
	for _, login := range [][3]string{
		{"contabo-login", fakeapi.APIUser, fakeapi.APIPassword},
		{firewallSecret, fakeapi.FirewallUser, fakeapi.FirewallPassword},
	} {
		if err := e.tool(ctx, "", "kubectl", "-n", system, "create", "secret", "generic", login[0],
			"--from-literal="+power.FileClientID+"="+fakeapi.ClientID, "--from-literal="+power.FileClientSecret+"="+fakeapi.ClientSecret,
			"--from-literal="+power.FileAPIUser+"="+login[1], "--from-literal="+power.FileAPIPassword+"="+login[2]); err != nil {
			return err
		}
	}
	e.observer = &observer{client: e.client, alerts: map[string]bool{}}
	go e.observer.run(ctx)
	return nil
}

func (e *test) valuesFile() string { return filepath.Join(e.work, "values.yaml") }

// fillIn returns the manifests with pods that leave a lost node after the given
// time.
func fillIn(seconds int) (string, error) {
	type volume struct {
		Name, Claim, Image string
		Seconds            int
	}
	data := struct {
		Image   string
		Volumes []volume
	}{insideImage, []volume{
		{statefulSet, "data-statefulset-0", insideImage, seconds}, {deployment, "data-deployment", insideImage, seconds}}}
	parsed, err := template.New("").Parse(manifests)
	if err != nil {
		return "", err
	}
	var text bytes.Buffer
	err = parsed.Execute(&text, data)
	return text.String(), err
}

// workload installs the storage and the two pods that write.
func (e *test) workload(ctx context.Context, seconds int) error {
	if e.seconds == seconds {
		return nil
	}
	text, err := fillIn(seconds)
	if err != nil {
		return err
	}
	if err := e.tool(ctx, text, "kubectl", "apply", "-f", "-"); err != nil {
		return err
	}
	for _, what := range []string{"daemonset/storage", "statefulset/" + statefulSet, "deployment/" + deployment} {
		if err := e.tool(ctx, "", "kubectl", "-n", namespace, "rollout", "status", what, "--timeout=5m"); err != nil {
			return err
		}
	}
	e.seconds = seconds
	return nil
}

func (e *test) install(ctx context.Context, dryRun bool) error {
	if e.dryRun != nil && *e.dryRun == dryRun {
		return nil
	}
	return e.release(ctx, dryRun)
}

// release installs the chart whatever is there already, with more arguments for helm
// that hold for this release only.
func (e *test) release(ctx context.Context, dryRun bool, more ...string) error {
	log.Printf("installing the chart with dryRun=%t %s", dryRun, strings.Join(more, " "))
	args := append([]string{"upgrade", "--install", controller.Name, "charts/" + controller.Name, "--namespace", system,
		"--values", e.valuesFile(), "--values", e.valuesFile() + ".timing", "--set", fmt.Sprintf("dryRun=%t", dryRun)}, more...)
	if err := e.tool(ctx, "", "helm", args...); err != nil {
		return err
	}
	if err := e.tool(ctx, "", "kubectl", "-n", system, "rollout", "status", "deployment/"+controller.Name, "--timeout=5m"); err != nil {
		return err
	}
	e.dryRun = &dryRun
	return e.eventually(ctx, "a copy of the controller leads", 4*time.Minute, e.led)
}

// led is whether the copy that holds the lease is alive and knows that it leads.
func (e *test) led() bool {
	leader := e.observer.now().leader()
	return podReady(leader) && strings.Contains(e.observer.metrics(context.Background(), leader.Name), "\ncontabo_ccm_leading 1")
}

func (e *test) eventually(ctx context.Context, what string, limit time.Duration, is func() bool) error {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if is() {
			return nil
		}
	}
	return fmt.Errorf("did not happen within %s: %s", limit, what)
}

func (e *test) patch(ctx context.Context, node, body string) error {
	_, err := e.client.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, []byte(body), metav1.PatchOptions{})
	return err
}

func (e *test) cordon(ctx context.Context, s *server, on bool) error {
	return e.patch(ctx, s.name, fmt.Sprintf(`{"spec":{"unschedulable":%t}}`, on))
}

func (e *test) workloadOn() string {
	s := e.observer.now()
	where := ""
	for _, app := range apps {
		p := s.newest(app, "")
		if !podReady(p) || where != "" && where != p.Spec.NodeName {
			return ""
		}
		where = p.Spec.NodeName
	}
	return where
}

// place moves both writers to a server.
func (e *test) place(ctx context.Context, on *server) error {
	if e.workloadOn() == on.name {
		return nil
	}
	for _, s := range e.servers {
		if s != on {
			if err := e.cordon(ctx, s, true); err != nil {
				return err
			}
		}
	}
	for _, app := range apps {
		if p := e.observer.now().newest(app, ""); p != nil && p.Spec.NodeName != on.name {
			if err := e.client.CoreV1().Pods(namespace).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil {
				return err
			}
		}
	}
	err := e.eventually(ctx, "both writers run on "+on.name, 3*time.Minute, func() bool { return e.workloadOn() == on.name })
	for _, s := range e.servers {
		err = errors.Join(err, e.cordon(ctx, s, false))
	}
	return err
}

// heal brings every server back and waits until the cluster is as it was in the
// beginning.
func (e *test) heal(ctx context.Context) error {
	began := time.Now()
	if err := e.contabo.open(ctx); err != nil {
		return err
	}
	e.contabo.be(normal)
	for _, s := range e.servers {
		on, err := s.running(ctx)
		if err != nil {
			return err
		}
		if !on || s.cut {
			if err := e.contabo.start(ctx, s); err != nil {
				return err
			}
		} else if _, err := s.do(ctx, "systemctl start kubelet"); err != nil {
			return err
		}
		e.contabo.say(s, "running")
	}
	uncordoned := e.eventually(ctx, "no node is cordoned", 5*time.Minute, func() bool {
		return !slices.ContainsFunc(e.servers, func(s *server) bool { return e.cordon(ctx, s, false) != nil })
	})
	if uncordoned != nil {
		return uncordoned
	}
	healthy := func() string {
		if !e.observer.answers() {
			return "the API server does not answer"
		}
		now := e.observer.now()
		for _, s := range e.servers {
			switch {
			case now.ready(s.name) != corev1.ConditionTrue:
				return s.name + " is not Ready"
			case now.fenced(s.name) || now.tainted(s.name):
				return s.name + " is still fenced"
			}
		}
		for _, p := range slices.Concat(now.workload, now.storage, now.copies) {
			if !podReady(&p) {
				return "pod " + p.Name + " is not Ready"
			}
		}
		if len(now.workload) != 2 || len(now.storage) != 3 || len(now.copies) != 2 {
			return "pods are missing"
		}
		if !e.led() {
			return "no copy leads"
		}
		return ""
	}
	missing := ""
	err := e.eventually(ctx, "the cluster is whole again", 10*time.Minute, func() bool { missing = healthy(); return missing == "" })
	if err != nil {
		return fmt.Errorf("%w: %s", err, missing)
	}
	log.Printf("the cluster is whole again after %s", time.Since(began).Round(time.Second))
	return nil
}

func (e *test) tearDownCluster(ctx context.Context) error {
	if err := e.kind(ctx, "delete", "cluster", "--name", clusterName, "--kubeconfig", e.kubeconfig()); err != nil {
		return err
	}
	if _, err := docker(ctx, "network", "inspect", network); err == nil {
		if _, err := docker(ctx, "network", "rm", network); err != nil {
			return err
		}
	}
	return nil
}

func (e *test) tearDown() error {
	if e.contabo != nil {
		e.contabo.close()
	}
	if e.keep {
		log.Printf("left in place: the cluster (KUBECONFIG=%s) and %s", e.kubeconfig(), e.work)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	err := e.tearDownCluster(ctx)
	// Docker can fail to end a container in time on a busy computer.
	for tries := 1; err != nil && tries < 4; tries++ {
		time.Sleep(20 * time.Second)
		err = e.tearDownCluster(ctx)
	}
	for _, name := range append([]string{image, insideImage}, e.pulled...) {
		if imageThere(ctx, name) {
			_, removed := docker(ctx, "image", "rm", name)
			err = errors.Join(err, removed)
		}
	}
	return errors.Join(err, os.RemoveAll(e.work))
}

func repositoryRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "..", "..")
	if !ok || !exists(filepath.Join(root, "go.mod")) {
		return "", errors.New("start it with `go run ./test/e2e` in the repository")
	}
	return root, nil
}
