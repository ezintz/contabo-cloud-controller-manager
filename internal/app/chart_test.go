package app_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/config"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/kubetest"
)

const (
	chart     = "../../charts/contabo-cloud-controller-manager"
	chartName = "contabo-cloud-controller-manager"
)

// render returns the chart's objects, except those of the Prometheus operator.
func render(t *testing.T, more ...string) []runtime.Object {
	t.Helper()
	return renderOnly(t, append([]string{"--values=" + chart + "/ci/test-values.yaml"}, more...)...)
}

// renderOnly leaves out the values for tests.
func renderOnly(t *testing.T, more ...string) []runtime.Object {
	t.Helper()
	args := append([]string{"template", chartName, chart, "--namespace=kube-system"}, more...)
	var problem bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "helm", args...)
	cmd.Stderr = &problem
	text, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm (needed for these tests): %v: %s", err, problem.String())
	}
	var objects []runtime.Object
	documents := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(text)))
	for {
		document, err := documents.Read()
		if errors.Is(err, io.EOF) {
			return objects
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(document)) == 0 || bytes.Contains(document, []byte("monitoring.coreos.com")) {
			continue
		}
		object, _, err := scheme.Codecs.UniversalDeserializer().Decode(document, nil, nil)
		if err != nil {
			t.Fatalf("%v in:\n%s", err, document)
		}
		objects = append(objects, object)
	}
}

func find[T runtime.Object](t *testing.T, objects []runtime.Object) T {
	t.Helper()
	for _, o := range objects {
		if found, ok := o.(T); ok {
			return found
		}
	}
	t.Fatalf("the chart has no %T", *new(T))
	return *new(T)
}

// withChartRights creates the chart's roles and returns a kubeconfig for its
// service account.
func withChartRights(t *testing.T, cluster *kubetest.Cluster) string {
	t.Helper()
	ctx := t.Context()
	for _, object := range render(t) {
		var err error
		switch o := object.(type) {
		case *rbacv1.ClusterRole:
			_, err = cluster.RbacV1().ClusterRoles().Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.ClusterRoleBinding:
			_, err = cluster.RbacV1().ClusterRoleBindings().Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.Role:
			_, err = cluster.RbacV1().Roles(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.RoleBinding:
			_, err = cluster.RbacV1().RoleBindings(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		}
		if err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	return kubetest.Kubeconfig(t, "system:serviceaccount:kube-system:"+chartName, "system:serviceaccounts", "system:authenticated")
}

func TestChartConfigurationIsUsable(t *testing.T) {
	c, err := config.Parse([]byte(find[*corev1.ConfigMap](t, render(t)).Data["config.yaml"]))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Fence.Enforce || len(c.Fence.Servers) != 3 || c.Fence.Servers["a"].InstanceID != firstID ||
		c.Fence.Timing.Delay != 11*time.Minute || c.Fence.Timing.ResumeDelay != 6*time.Minute || c.Contabo.CallTimeout != 14*time.Second || c.Contabo.CheckEvery != 2*time.Hour {
		t.Errorf("got %+v", c)
	}
	if f := c.Firewall; f == nil || !f.Enforce || f.Cluster != "test" || len(f.Allow) != 2 || f.CloseDelay != 7*time.Minute || f.CompareEvery != 5*time.Minute {
		t.Errorf("firewall: %+v", f)
	}
	c, err = config.Parse([]byte(find[*corev1.ConfigMap](t, renderOnly(t, "--set=credentialsSecret=login",
		"--set=nodes[0].name=a", "--set=nodes[0].instanceId=203456781", "--set=nodes[0].address=192.0.2.1")).Data["config.yaml"]))
	if err != nil {
		t.Fatal(err)
	}
	if c.Fence.Enforce {
		t.Error("without a word about it, the chart lets the controller act")
	}
	if c.Firewall != nil {
		t.Error("without a word about it, the chart opens ports")
	}
}

// The rights are few enough to be listed here in full. A dry run cannot change
// a node even if the program had a mistake.
func TestChartRights(t *testing.T) {
	list := func(objects []runtime.Object) string {
		var lines []string
		for _, object := range objects {
			var where string
			var rules []rbacv1.PolicyRule
			switch o := object.(type) {
			case *rbacv1.ClusterRole:
				where, rules = "cluster", o.Rules
			case *rbacv1.Role:
				where, rules = o.Namespace, o.Rules
			}
			for _, r := range rules {
				line := where + ": " + strings.Join(r.Verbs, ",") + " " + strings.Join(r.Resources, ",")
				if len(r.ResourceNames) > 0 {
					line += " " + strings.Join(r.ResourceNames, ",")
				}
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	const dry = `cluster: list,watch nodes
cluster: list,watch pods
cluster: list,watch volumeattachments
`
	const ports = `cluster: list,watch services
cluster: create,patch events
`
	const rest = `kube-system: get,update leases contabo-cloud-controller-manager
kube-system: create leases
default: create,patch events
kube-system: create,patch events`
	const off = "--set=firewall.enabled=false"
	if got := list(render(t, "--set=dryRun=true", off)); !sameLines(got, dry+rest) {
		t.Errorf("dry run:\n%s", got)
	}
	if got := list(render(t, off)); !sameLines(got, dry+"cluster: patch nodes a,b,c\n"+rest) {
		t.Errorf("acting:\n%s", got)
	}
	if got := list(render(t)); !sameLines(got, dry+"cluster: patch nodes a,b,c\n"+ports+rest) {
		t.Errorf("with the firewall:\n%s", got)
	}
}

// Kubernetes does not start a pod whose Secret is missing. For the firewall's login
// that would leave nobody to watch over lost nodes.
func TestChartPodStartsWithoutTheFirewallLogin(t *testing.T) {
	for _, v := range find[*appsv1.Deployment](t, render(t)).Spec.Template.Spec.Volumes {
		if v.Name == "firewall-credentials" {
			if v.Secret.SecretName != "contabo-firewall-login" || v.Secret.Optional == nil || !*v.Secret.Optional {
				t.Errorf("got %+v", v.Secret)
			}
			return
		}
	}
	t.Error("the login for the firewall is not mounted")
}

// The API server itself checks the pod against the level "restricted".
func TestChartPodIsRestricted(t *testing.T) {
	cluster := kubetest.New(t, time.Now(), "a", "b", "c")
	ctx := t.Context()
	_, err := cluster.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "restricted", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"}}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	template := find[*appsv1.Deployment](t, render(t)).Spec.Template
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-", Labels: template.Labels}, Spec: template.Spec}
	onlyCheck := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	if _, err := cluster.CoreV1().Pods("restricted").Create(ctx, pod, onlyCheck); err != nil {
		t.Error(err)
	}
	pod.Spec.HostNetwork = true
	if _, err := cluster.CoreV1().Pods("restricted").Create(ctx, pod, onlyCheck); err == nil {
		t.Error("the check does not work: a pod on the host's network passes")
	}
}

func sameLines(a, b string) bool {
	return slices.Equal(slices.Sorted(strings.SplitSeq(a, "\n")), slices.Sorted(strings.SplitSeq(b, "\n")))
}
