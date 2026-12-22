/*
Copyright 2024 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

// ErrNoPendingPod is returned by GetPendingPod when no Pod on the node
// carries HAMi's bind-time annotations, typically because kubelet is
// asking Allocate for a Pod that a different scheduler or a second device
// plugin placed on this node's kubelet-reported device ids, outside HAMi's
// own scheduling flow.
var ErrNoPendingPod = errors.New("no binding pod found")

func GetNode(nodename string) (*corev1.Node, error) {
	if nodename == "" {
		klog.ErrorS(nil, "Node name is empty")
		return nil, fmt.Errorf("nodename is empty")
	}

	klog.V(5).InfoS("Fetching node", "nodeName", nodename)
	n, err := GetClient().CoreV1().Nodes().Get(context.Background(), nodename, metav1.GetOptions{})
	if err != nil {
		switch {
		case apierrors.IsNotFound(err):
			klog.ErrorS(err, "Node not found", "nodeName", nodename)
			return nil, fmt.Errorf("node %s not found", nodename)
		case apierrors.IsUnauthorized(err):
			klog.ErrorS(err, "Unauthorized to access node", "nodeName", nodename)
			return nil, fmt.Errorf("unauthorized to access node %s", nodename)
		default:
			klog.ErrorS(err, "Failed to get node", "nodeName", nodename)
			return nil, fmt.Errorf("failed to get node %s: %w", nodename, err)
		}
	}

	klog.V(5).InfoS("Successfully fetched node", "nodeName", nodename)
	return n, nil
}

func GetPendingPod(ctx context.Context, node string) (*corev1.Pod, error) {
	pod, err := GetAllocatePodByNode(ctx, node)
	if err != nil {
		return nil, err
	}
	if pod != nil {
		return pod, nil
	}
	// filter pods for this node.
	selector := fmt.Sprintf("spec.nodeName=%s", node)
	podListOptions := metav1.ListOptions{
		FieldSelector: selector,
	}
	podlist, err := GetClient().CoreV1().Pods("").List(ctx, podListOptions)
	if err != nil {
		return nil, err
	}
	for _, p := range podlist.Items {
		if p.Status.Phase != corev1.PodPending {
			continue
		}
		if _, ok := p.Annotations[BindTimeAnnotations]; !ok {
			continue
		}
		if p.Annotations[DeviceBindPhase] != DeviceBindAllocating {
			continue
		}
		if p.Annotations[AssignedNodeAnnotations] == node {
			return &p, nil
		}
	}
	return nil, fmt.Errorf("%w on node %s", ErrNoPendingPod, node)
}

func GetAllocatePodByNode(ctx context.Context, nodeName string) (*corev1.Pod, error) {
	node, err := GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if value, ok := node.Annotations[NodeLockKey]; ok {
		klog.V(2).Infof("node annotation key is %s, value is %s ", NodeLockKey, value)
		_, ns, name, err := ParseNodeLock(value)
		if err != nil {
			return nil, err
		}
		if ns == "" || name == "" {
			return nil, nil
		}
		pod, err := GetClient().CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			// The lock owner is gone; let the caller scan for the pending pod.
			return nil, nil
		}
		return pod, err
	}
	return nil, nil
}

// PatchNodeStatusCapacity sets the given resources in the node's status capacity and allocatable.
func PatchNodeStatusCapacity(node *corev1.Node, resources corev1.ResourceList) error {
	if len(resources) == 0 {
		return nil
	}
	type status struct {
		Capacity    corev1.ResourceList `json:"capacity"`
		Allocatable corev1.ResourceList `json:"allocatable"`
	}
	bytes, err := json.Marshal(struct {
		Status status `json:"status"`
	}{status{Capacity: resources, Allocatable: resources}})
	if err != nil {
		return err
	}
	_, err = GetClient().CoreV1().Nodes().
		Patch(context.Background(), node.Name, k8stypes.StrategicMergePatchType, bytes, metav1.PatchOptions{}, "status")
	return err
}

// ClearNodeStatusCapacity removes the named resources from the node's status
// capacity and allocatable when it still lists them. Kubelet never drops an
// extended resource it does not advertise itself, so a value patched earlier
// stays until something removes it.
func ClearNodeStatusCapacity(node *corev1.Node, names ...corev1.ResourceName) error {
	stale := map[string]any{}
	for _, n := range names {
		_, inCapacity := node.Status.Capacity[n]
		_, inAllocatable := node.Status.Allocatable[n]
		if inCapacity || inAllocatable {
			stale[string(n)] = nil
		}
	}
	if len(stale) == 0 {
		return nil
	}
	bytes, err := json.Marshal(map[string]any{"status": map[string]any{"capacity": stale, "allocatable": stale}})
	if err != nil {
		return err
	}
	_, err = GetClient().CoreV1().Nodes().
		Patch(context.Background(), node.Name, k8stypes.StrategicMergePatchType, bytes, metav1.PatchOptions{}, "status")
	return err
}

func PatchNodeAnnotations(node *corev1.Node, annotations map[string]string) error {
	type patchMetadata struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	type patchNode struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchNode{}
	p.Metadata.Annotations = annotations

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = GetClient().CoreV1().Nodes().
		Patch(context.Background(), node.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.Infoln("annotations=", annotations)
		klog.Infof("patch node %v failed, %v", node.Name, err)
	}
	return err
}

func PatchPodAnnotations(pod *corev1.Pod, annotations map[string]string) error {
	type patchMetadata struct {
		Annotations map[string]string `json:"annotations,omitempty"`
		Labels      map[string]string `json:"labels,omitempty"`
	}
	type patchPod struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchPod{}
	p.Metadata.Annotations = annotations
	label := make(map[string]string)
	if v, ok := annotations[AssignedNodeAnnotations]; ok && v != "" {
		label[AssignedNodeAnnotations] = v
		p.Metadata.Labels = label
	}

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	klog.V(5).Infof("patch pod %s/%s annotation content is %s", pod.Namespace, pod.Name, string(bytes))
	_, err = GetClient().CoreV1().Pods(pod.Namespace).
		Patch(context.Background(), pod.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.Infof("patch pod %v failed, %v", pod.Name, err)
	}
	return err
}

func IsPodInTerminatedState(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

// IsSidecarContainer reports whether an init container keeps running beside
// the app containers (restartPolicy Always).
func IsSidecarContainer(c *corev1.Container) bool {
	return c != nil && c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// IsRegularInitContainer reports whether name is an init container that runs
// to completion before the app containers start, so it never runs beside them.
func IsRegularInitContainer(p *corev1.Pod, name string) bool {
	for i := range p.Spec.InitContainers {
		if p.Spec.InitContainers[i].Name == name {
			return !IsSidecarContainer(&p.Spec.InitContainers[i])
		}
	}
	return false
}

// AllRegularInitContainersSucceeded reports whether every init container that
// is not a sidecar has exited with code 0, as the HAMi scheduler checks before
// it stops counting their devices.
func AllRegularInitContainersSucceeded(p *corev1.Pod) bool {
	if len(p.Spec.InitContainers) == 0 {
		return false
	}
	status := make(map[string]corev1.ContainerStatus, len(p.Status.InitContainerStatuses))
	for _, s := range p.Status.InitContainerStatuses {
		status[s.Name] = s
	}
	for i := range p.Spec.InitContainers {
		c := &p.Spec.InitContainers[i]
		if IsSidecarContainer(c) {
			continue
		}
		s, ok := status[c.Name]
		if !ok || s.State.Terminated == nil || s.State.Terminated.ExitCode != 0 {
			return false
		}
	}
	return true
}

// PodAllocationTrySuccess releases the node lock once no container of the pod
// has devices left in its to-allocate annotation.
func PodAllocationTrySuccess(nodeName string, lockName string, pod *corev1.Pod) {
	// Nothing calls this again for the pod, so one failed read would leave the
	// node locked until the lock expires.
	var refreshed *corev1.Pod
	err := retry.OnError(retry.DefaultBackoff, func(err error) bool { return !apierrors.IsNotFound(err) }, func() (err error) {
		refreshed, err = GetClient().CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		return err
	})
	if err != nil {
		klog.Errorf("Error getting pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}
	klog.Infof("Trying allocation success: %s", refreshed.Annotations[DeviceToAllocate])
	pdevices, err := DecodePodDevices(InRequestDevices, refreshed.Annotations)
	if err != nil {
		klog.Errorf("Error decoding pod %s/%s devices: %v", pod.Namespace, pod.Name, err)
		return
	}
	for _, pd := range pdevices {
		for _, ctrdevs := range pd {
			if len(ctrdevs) > 0 {
				return
			}
		}
	}
	klog.Infof("All devices allocate success, releasing lock")
	PodAllocationSuccess(nodeName, pod, lockName)
}

func PodAllocationSuccess(nodeName string, pod *corev1.Pod, lockName string) {
	klog.Infof("Pod allocation successful for pod %s/%s on node %s", pod.Namespace, pod.Name, nodeName)
	updatePodAnnotationsAndReleaseLock(nodeName, pod, lockName, DeviceBindSuccess)
}

func updatePodAnnotationsAndReleaseLock(nodeName string, pod *corev1.Pod, lockName string, deviceBindPhase string) {
	newAnnos := map[string]string{DeviceBindPhase: deviceBindPhase}
	if err := PatchPodAnnotations(pod, newAnnos); err != nil {
		klog.Errorf("Failed to patch pod annotations for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	if err := ReleaseNodeLock(nodeName, pod, false); err != nil {
		klog.Errorf("Failed to release node lock for node %s and lock %s: %v", nodeName, lockName, err)
	}
}

func PodAllocationFailed(nodeName string, pod *corev1.Pod, lockName string) {
	klog.Infof("Pod allocation failed for pod %s/%s on node %s", pod.Namespace, pod.Name, nodeName)
	updatePodAnnotationsAndReleaseLock(nodeName, pod, lockName, DeviceBindFailed)
}

func GetNextDeviceRequest(dtype string, p corev1.Pod) (corev1.Container, ContainerDevices, error) {
	pdevices, err := DecodePodDevices(InRequestDevices, p.Annotations)
	if err != nil {
		return corev1.Container{}, ContainerDevices{}, err
	}
	klog.Infof("pod annotation decode value is %+v", pdevices)
	res := ContainerDevices{}

	pd, ok := pdevices[dtype]
	if !ok {
		return corev1.Container{}, res, fmt.Errorf("device request not found")
	}
	initCount := len(p.Spec.InitContainers)
	for ctridx, ctrDevice := range pd {
		if len(ctrDevice) == 0 {
			continue
		}
		// the annotation lists init containers first, then app containers
		if ctridx < initCount {
			return p.Spec.InitContainers[ctridx], ctrDevice, nil
		}
		// a stale or hand-edited annotation can list more containers than
		// the pod has; refuse it instead of panicking in Allocate
		if ctridx-initCount >= len(p.Spec.Containers) {
			return corev1.Container{}, res, fmt.Errorf("device request for container %d, pod has %d init and %d app containers", ctridx, initCount, len(p.Spec.Containers))
		}
		return p.Spec.Containers[ctridx-initCount], ctrDevice, nil
	}
	return corev1.Container{}, res, fmt.Errorf("device request not found")
}

func EraseNextDeviceTypeFromAnnotation(dtype string, p corev1.Pod) error {
	pdevices, err := DecodePodDevices(InRequestDevices, p.Annotations)
	if err != nil {
		return err
	}
	res := PodSingleDevice{}
	pd, ok := pdevices[dtype]
	if !ok {
		return fmt.Errorf("erase device annotation not found")
	}
	found := false
	for _, val := range pd {
		if found {
			res = append(res, val)
		} else {
			if len(val) > 0 {
				found = true
				res = append(res, ContainerDevices{})
			} else {
				res = append(res, val)
			}
		}
	}
	klog.Infoln("After erase res=", res)
	newannos := make(map[string]string)
	newannos[InRequestDevices[dtype]] = EncodePodSingleDevice(res)
	return PatchPodAnnotations(&p, newannos)
}
