// Package kubetest gives tests a real Kubernetes API server with its etcd, and
// nothing else: there are no kubelets, no scheduler and no controllers. Nodes,
// pods and volume attachments are only objects, and the test does to them what
// the missing parts would do.
//
// The two programs come from setup-envtest; `make envtest` downloads them into
// build/envtest.
package kubetest

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var environment *envtest.Environment

// Main runs a package's tests with the API server; call it from TestMain.
func Main(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		found, _ := filepath.Glob(filepath.Join(root(), "build", "envtest", "k8s", "*-"+runtime.GOOS+"-"+runtime.GOARCH))
		if len(found) == 0 {
			fmt.Fprintln(os.Stderr, "these tests need the Kubernetes API server: run `make envtest` once")
			return 1
		}
		slices.Sort(found)
		_ = os.Setenv("KUBEBUILDER_ASSETS", found[len(found)-1])
	}
	environment = &envtest.Environment{}
	if _, err := environment.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "starting the API server:", err)
		return 1
	}
	defer func() { _ = environment.Stop() }()
	return m.Run()
}

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// Kubeconfig writes a kubeconfig for a user that has only the rights RBAC gives
// it, and returns its path.
func Kubeconfig(t testing.TB, user string, groups ...string) string {
	t.Helper()
	u, err := environment.AddUser(envtest.User{Name: user, Groups: groups}, nil)
	if err != nil {
		t.Fatal(err)
	}
	text, err := u.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, text, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Cluster is the API server with nodes in it.
type Cluster struct {
	kubernetes.Interface
	t testing.TB
}

// New empties the cluster and gives it nodes that have been Ready for a day.
func New(t testing.TB, now time.Time, names ...string) *Cluster {
	t.Helper()
	client, err := kubernetes.NewForConfig(environment.Config)
	if err != nil {
		t.Fatal(err)
	}
	c := &Cluster{client, t}
	ctx := context.Background()
	atOnce := metav1.DeleteOptions{GracePeriodSeconds: new(int64)}
	c.must(client.CoreV1().Nodes().DeleteCollection(ctx, atOnce, metav1.ListOptions{}))
	c.must(client.CoreV1().Pods("default").DeleteCollection(ctx, atOnce, metav1.ListOptions{}))
	c.must(client.StorageV1().VolumeAttachments().DeleteCollection(ctx, atOnce, metav1.ListOptions{}))
	c.must(client.CoreV1().Events("default").DeleteCollection(ctx, atOnce, metav1.ListOptions{}))
	c.must(client.CoordinationV1().Leases("kube-system").DeleteCollection(ctx, atOnce, metav1.ListOptions{}))
	services, err := client.CoreV1().Services("default").List(ctx, metav1.ListOptions{})
	c.must(err)
	for _, s := range services.Items {
		// This one is the API server's own.
		if s.Name != "kubernetes" {
			c.must(client.CoreV1().Services("default").Delete(ctx, s.Name, atOnce))
		}
	}
	for _, name := range names {
		_, err := client.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		c.must(err)
		c.status(name, corev1.ConditionTrue, now.Add(-24*time.Hour), name+"-boot-1")
	}
	return c
}

func (c *Cluster) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

// Through returns a client whose requests go through hook first; its error
// keeps a request from being sent.
func (c *Cluster) Through(hook func(*http.Request) error) kubernetes.Interface {
	c.t.Helper()
	config := rest.CopyConfig(environment.Config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			if err := hook(r); err != nil {
				return nil, err
			}
			return next.RoundTrip(r)
		})
	})
	client, err := kubernetes.NewForConfig(config)
	c.must(err)
	return client
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (c *Cluster) Node(name string) *corev1.Node {
	c.t.Helper()
	n, err := c.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	c.must(err)
	return n
}

// Change edits a Node as a person would.
func (c *Cluster) Change(name string, change func(*corev1.Node)) {
	c.t.Helper()
	for {
		n := c.Node(name)
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		change(n)
		_, err := c.CoreV1().Nodes().Update(context.Background(), n, metav1.UpdateOptions{})
		if !apierrors.IsConflict(err) {
			c.must(err)
			return
		}
	}
}

func (c *Cluster) status(name string, ready corev1.ConditionStatus, since time.Time, bootID string) {
	c.t.Helper()
	for {
		n := c.Node(name)
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, LastTransitionTime: metav1.NewTime(since)}}
		if bootID != "" {
			n.Status.NodeInfo.BootID = bootID
		}
		_, err := c.CoreV1().Nodes().UpdateStatus(context.Background(), n, metav1.UpdateOptions{})
		if !apierrors.IsConflict(err) {
			c.must(err)
			return
		}
	}
}

// Silence does what Kubernetes does when a kubelet stops reporting.
func (c *Cluster) Silence(name string, since time.Time) {
	c.t.Helper()
	c.status(name, corev1.ConditionUnknown, since, "")
}

// Lose silences a node with a pod on it that uses a volume, and has the pod
// told to end, which it never does.
func (c *Cluster) Lose(name string, since time.Time) {
	c.t.Helper()
	c.Silence(name, since)
	c.Pod("database-"+name, name, true)
	c.must(c.CoreV1().Pods("default").Delete(context.Background(), "database-"+name, metav1.DeleteOptions{}))
	c.Attach("volume-"+name, name)
}

// Pod puts a pod on a node.
func (c *Cluster) Pod(name, node string, withVolume bool) {
	c.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "main", Image: "example.com/none"}}},
	}
	if withVolume {
		pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}}}
	}
	_, err := c.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	c.must(err)
}

func (c *Cluster) Attach(name, node string) {
	c.t.Helper()
	ctx := context.Background()
	a, err := c.StorageV1().VolumeAttachments().Create(ctx, &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       storagev1.VolumeAttachmentSpec{Attacher: "example.com", NodeName: node, Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &name}},
	}, metav1.CreateOptions{})
	c.must(err)
	a.Status.Attached = true
	_, err = c.StorageV1().VolumeAttachments().UpdateStatus(ctx, a, metav1.UpdateOptions{})
	c.must(err)
}

// Release does what Kubernetes does on the taint: it removes the pod by force
// and detaches the volume.
func (c *Cluster) Release(name string) {
	c.t.Helper()
	ctx := context.Background()
	c.must(c.CoreV1().Pods("default").Delete(ctx, "database-"+name, metav1.DeleteOptions{GracePeriodSeconds: new(int64)}))
	c.must(c.StorageV1().VolumeAttachments().Delete(ctx, "volume-"+name, metav1.DeleteOptions{}))
}

// Return has a node report again; fresh is whether its server was started anew.
func (c *Cluster) Return(name string, since time.Time, fresh bool) {
	c.t.Helper()
	bootID := ""
	if fresh {
		bootID = c.Node(name).Status.NodeInfo.BootID + "+"
	}
	c.status(name, corev1.ConditionTrue, since, bootID)
}

// Service makes one of the type LoadBalancer for TCP ports, or changes the one of that
// name; change may alter it first.
func (c *Cluster) Service(name string, annotations map[string]string, change func(*corev1.Service), ports ...int32) {
	c.t.Helper()
	ctx := context.Background()
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}, Spec: corev1.ServiceSpec{
		Type: corev1.ServiceTypeLoadBalancer, Selector: map[string]string{"app": name}}}
	for _, port := range ports {
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: fmt.Sprintf("p%d", port), Port: port, Protocol: corev1.ProtocolTCP})
	}
	if change != nil {
		change(s)
	}
	_, err := c.CoreV1().Services("default").Create(ctx, s, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		var there *corev1.Service
		there, err = c.CoreV1().Services("default").Get(ctx, name, metav1.GetOptions{})
		c.must(err)
		s.ResourceVersion = there.ResourceVersion
		_, err = c.CoreV1().Services("default").Update(ctx, s, metav1.UpdateOptions{})
	}
	c.must(err)
}

func (c *Cluster) DeleteService(name string) {
	c.t.Helper()
	c.must(c.CoreV1().Services("default").Delete(context.Background(), name, metav1.DeleteOptions{}))
}
