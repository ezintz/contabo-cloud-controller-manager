package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	storagelisters "k8s.io/client-go/listers/storage/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// snapshot is what one decision is made from. Its objects belong to the cache
// and must not be changed.
type snapshot struct {
	nodes       []*corev1.Node
	pods        []*corev1.Pod // at least those on nodes that are lost
	attachments []*storagev1.VolumeAttachment
}

type reader interface {
	read(ctx context.Context) (snapshot, error)
}

func (s snapshot) node(name string) *corev1.Node {
	for _, n := range s.nodes {
		if n.Name == name {
			return n
		}
	}
	return nil
}

func (s snapshot) fenceNodes() []fence.Node {
	nodes := make([]fence.Node, 0, len(s.nodes))
	for _, n := range s.nodes {
		ready, since := readiness(n)
		nodes = append(nodes, fence.Node{
			Name: n.Name, Ready: ready, ReadySince: since,
			Cordoned: n.Spec.Unschedulable, BootID: n.Status.NodeInfo.BootID, Annotations: n.Annotations,
			OutOfService: slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == fence.TaintKey }),
			TerminatingPod: slices.ContainsFunc(s.pods, func(p *corev1.Pod) bool {
				return p.Spec.NodeName == n.Name && stuck(p)
			}),
			VolumeAttachment: slices.ContainsFunc(s.attachments, func(a *storagev1.VolumeAttachment) bool {
				return a.Spec.NodeName == n.Name && a.Status.Attached
			}),
		})
	}
	return nodes
}

// readiness of a node without the condition is empty, which counts neither as
// Ready nor as lost: its kubelet has never reported.
func readiness(n *corev1.Node) (fence.Ready, time.Time) {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return fence.Ready(c.Status), c.LastTransitionTime.Time
		}
	}
	return "", time.Time{}
}

// stuck is whether a pod with a volume claim was told to end and has not. Pods
// without one say nothing: also the copy of this controller that ran on a lost
// node stays "Terminating" there, and nobody waits for it.
func stuck(p *corev1.Pod) bool {
	if p.DeletionTimestamp == nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	return slices.ContainsFunc(p.Spec.Volumes, func(v corev1.Volume) bool {
		return v.PersistentVolumeClaim != nil || v.Ephemeral != nil
	})
}

// liveReader asks the API server. Without a resource version in the request it
// answers with what a majority of etcd agrees on.
type liveReader struct{ client kubernetes.Interface }

func (r liveReader) read(ctx context.Context) (snapshot, error) {
	var s snapshot
	nodes, err := r.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	lost := false
	for i := range nodes.Items {
		n := &nodes.Items[i]
		s.nodes = append(s.nodes, n)
		if ready, _ := readiness(n); ready != fence.ReadyUnknown {
			continue
		}
		lost = true
		pods, err := r.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("spec.nodeName", n.Name).String(),
		})
		if err != nil {
			return s, err
		}
		for j := range pods.Items {
			s.pods = append(s.pods, &pods.Items[j])
		}
	}
	if !lost {
		return s, nil
	}
	attachments, err := r.client.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	for i := range attachments.Items {
		s.attachments = append(s.attachments, &attachments.Items[i])
	}
	return s, nil
}

type cacheReader struct {
	nodes       corelisters.NodeLister
	pods        corelisters.PodLister
	attachments storagelisters.VolumeAttachmentLister
}

func (r cacheReader) read(context.Context) (snapshot, error) {
	var s snapshot
	var err error
	if s.nodes, err = r.nodes.List(labels.Everything()); err != nil {
		return s, err
	}
	pods, err := r.pods.List(labels.Everything())
	if err != nil {
		return s, err
	}
	for _, p := range pods {
		if stuck(p) {
			s.pods = append(s.pods, p)
		}
	}
	s.attachments, err = r.attachments.List(labels.Everything())
	return s, err
}

// Watch keeps a cache of the cluster until ctx ends and runs the controller on
// it, with an early step whenever something relevant changes.
func (c *Controller) Watch(ctx context.Context) error {
	factory := informers.NewSharedInformerFactoryWithOptions(c.Client, 0, informers.WithTransform(shrink))
	nodes, pods, attachments := factory.Core().V1().Nodes(), factory.Core().V1().Pods(), factory.Storage().V1().VolumeAttachments()

	changed := make(chan struct{}, 1)
	look := func(object any) {
		if gone, ok := object.(cache.DeletedFinalStateUnknown); ok {
			object = gone.Obj
		}
		if p, isPod := object.(*corev1.Pod); isPod && p.DeletionTimestamp == nil {
			return
		}
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	handler := cache.ResourceEventHandlerFuncs{AddFunc: look, UpdateFunc: func(_, now any) { look(now) }, DeleteFunc: look}
	var synced []cache.InformerSynced
	for _, informer := range []cache.SharedIndexInformer{nodes.Informer(), pods.Informer(), attachments.Informer()} {
		registration, err := informer.AddEventHandler(handler)
		if err != nil {
			return err
		}
		synced = append(synced, registration.HasSynced)
	}
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		return fmt.Errorf("the cluster could not be read before the controller had to end: %w", context.Cause(ctx))
	}
	c.cached = cacheReader{nodes.Lister(), pods.Lister(), attachments.Lister()}
	c.Run(ctx, changed)
	return nil
}

// shrink drops what no decision needs before an object is cached: the cache has
// every pod of the cluster, and their environment is nothing to keep around.
func shrink(object any) (any, error) {
	switch o := object.(type) {
	case *corev1.Pod:
		small := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: o.Name, Namespace: o.Namespace, UID: o.UID, ResourceVersion: o.ResourceVersion, DeletionTimestamp: o.DeletionTimestamp,
		}}
		small.Spec.NodeName, small.Status.Phase = o.Spec.NodeName, o.Status.Phase
		for _, v := range o.Spec.Volumes {
			if v.PersistentVolumeClaim != nil || v.Ephemeral != nil {
				small.Spec.Volumes = append(small.Spec.Volumes, v)
			}
		}
		return small, nil
	case *corev1.Node:
		o.ManagedFields, o.Status.Images = nil, nil
	}
	return object, nil
}
