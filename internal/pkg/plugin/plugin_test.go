/**
 * Copyright 2018 Advanced Micro Devices, Inc.  All rights reserved.
 *
 *  Licensed under the Apache License, Version 2.0 (the "License");
 *  you may not use this file except in compliance with the License.
 *  You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 *  Unless required by applicable law or agreed to in writing, software
 *  distributed under the License is distributed on an "AS IS" BASIS,
 *  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  See the License for the specific language governing permissions and
 *  limitations under the License.
**/

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdgpu"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdsmi"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/cuallocation"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/dmem"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/utils"
	"github.com/kubevirt/device-plugin-manager/pkg/dpm"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func TestDeviceDataFromAMDSMIUUID(t *testing.T) {
	p := &AMDGPUPlugin{
		AMDGPUs: map[string]map[string]interface{}{
			"0000:83:00.0": {"card": 1},
		},
		amdSMIUUIDToTopology: map[string]string{
			"8eff74b5-0000-1000-801b-b56457addd1b": "0000:83:00.0",
		},
		amdSMIUUIDToROCrUUID: map[string]string{
			"8eff74b5-0000-1000-801b-b56457addd1b": "GPU-466450b96fbde849",
		},
	}

	device, err := p.deviceDataFromAllocationUUID("8eff74b5-0000-1000-801b-b56457addd1b")
	if err != nil {
		t.Fatalf("resolve AMD SMI UUID: %v", err)
	}
	if device["card"] != 1 {
		t.Fatalf("resolved device = %#v, want card 1", device)
	}
	rocrUUID, err := p.rocrUUIDFromAllocationUUID("8eff74b5-0000-1000-801b-b56457addd1b")
	if err != nil {
		t.Fatalf("resolve ROCr UUID: %v", err)
	}
	if rocrUUID != "GPU-466450b96fbde849" {
		t.Fatalf("ROCr UUID = %q", rocrUUID)
	}
}

func TestBuildCUAllocationsFromPods(t *testing.T) {
	p := &AMDGPUPlugin{deviceCache: []*utils.DeviceInfo{
		{ID: "node~gpu0", Devcore: 8},
		{ID: "node~gpu1", Devcore: 8},
	}}
	pods := []corev1.Pod{
		makeCUPod("running-a", corev1.PodRunning, `{"node~gpu0":"0-3"}`),
		makeCUPod("running-b", corev1.PodPending, `{"node~gpu0":"4-5","node~gpu1":"0"}`),
		makeCUPod("completed", corev1.PodSucceeded, `{"node~gpu0":"6-7"}`),
		makeCUPod("failed", corev1.PodFailed, `{"node~gpu1":"1-7"}`),
	}

	allocations, err := p.buildCUAllocations(pods)
	if err != nil {
		t.Fatalf("build CU allocations: %v", err)
	}
	assertAllocationWord(t, allocations, "node~gpu0", 0x3f)
	assertAllocationWord(t, allocations, "node~gpu1", 0x01)
}

func TestBuildCUAllocationsRejectsOverlap(t *testing.T) {
	p := &AMDGPUPlugin{deviceCache: []*utils.DeviceInfo{{ID: "node~gpu0", Devcore: 8}}}
	pods := []corev1.Pod{
		makeCUPod("pod-a", corev1.PodRunning, `{"node~gpu0":"0-3"}`),
		makeCUPod("pod-b", corev1.PodRunning, `{"node~gpu0":"3-4"}`),
	}

	_, err := p.buildCUAllocations(pods)
	if err == nil {
		t.Fatal("expected overlapping allocation to fail")
	}
	for _, want := range []string{"node~gpu0", "CU 3", "default/pod-a", "default/pod-b"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("overlap error %q does not contain %q", err, want)
		}
	}
}

func TestBuildCUAllocationsRejectsOutOfRangeCU(t *testing.T) {
	p := &AMDGPUPlugin{deviceCache: []*utils.DeviceInfo{{ID: "node~gpu0", Devcore: 8}}}
	_, err := p.buildCUAllocations([]corev1.Pod{
		makeCUPod("invalid", corev1.PodRunning, `{"node~gpu0":"8"}`),
	})
	if err == nil || !strings.Contains(err.Error(), "out of bounds") {
		t.Fatalf("expected out-of-range error, got %v", err)
	}
}

// A pod on a GPU that is no longer registered must not block the other GPUs.
func TestBuildCUAllocationsIgnoresUnregisteredGPU(t *testing.T) {
	p := &AMDGPUPlugin{operatingMode: "cu", deviceCache: []*utils.DeviceInfo{{ID: "uuid-b", Devcore: 8}}}
	allocations, err := p.buildCUAllocations([]corev1.Pod{
		makeCUPod("gone", corev1.PodRunning, `{"uuid-a":"0-3"}`),
		makeCUPod("live", corev1.PodRunning, `{"uuid-b":"4-5"}`),
	})
	if err != nil {
		t.Fatalf("a pod on an unregistered GPU blocks the node: %v", err)
	}
	assertAllocationWord(t, allocations, "uuid-b", 0x30)

	// Ids of another operating mode may name CUs of a registered GPU.
	for _, id := range []string{"uuid-b#spx", "GPU-466450b96fbde849"} {
		if _, err := p.buildCUAllocations([]corev1.Pod{makeCUPod("old", corev1.PodRunning, `{"`+id+`":"0-3"}`)}); err == nil {
			t.Errorf("CUs held under %s were ignored", id)
		}
	}
}

func TestNextAllocationUsesPersistedPodState(t *testing.T) {
	const (
		uuid     = "node~gpu0"
		totalCUs = 8
	)
	p := &AMDGPUPlugin{deviceCache: []*utils.DeviceInfo{{ID: uuid, Devcore: totalCUs}}}

	// This is the only state left after a plugin restart or before any informer
	// event: the first Pod's durable annotation.
	occupied, err := p.buildCUAllocations([]corev1.Pod{
		makeCUPod("first", corev1.PodRunning, `{"node~gpu0":"0-3"}`),
	})
	if err != nil {
		t.Fatalf("rebuild first Pod allocation: %v", err)
	}
	_, delta, err := cuallocation.AllocateN(occupied[uuid], totalCUs, 4, 1)
	if err != nil {
		t.Fatalf("allocate second Pod: %v", err)
	}
	if delta[0] != 0xf0 {
		t.Fatalf("second allocation = %#x, want %#x", delta[0], uint64(0xf0))
	}
}

func makeCUPod(name string, phase corev1.PodPhase, allocation string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      name,
			Annotations: map[string]string{
				utils.CuAllocation: allocation,
			},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func assertAllocationWord(t *testing.T, allocations map[string]cuallocation.Allocation, uuid string, want uint64) {
	t.Helper()
	allocation, ok := allocations[uuid]
	if !ok || len(allocation) == 0 {
		t.Fatalf("allocation for %s is missing", uuid)
	}
	if allocation[0] != want {
		t.Fatalf("allocation word for %s = %#x, want %#x", uuid, allocation[0], want)
	}
}

func TestIsWholeGPU(t *testing.T) {
	p := &AMDGPUPlugin{deviceCache: []*utils.DeviceInfo{
		{ID: "a", Devcore: 32, Devmem: 16304, CustomInfo: map[string]any{"pciBDF": "0000:06:00.0"}},
		{ID: "b", Devcore: 32, Devmem: 16304},
	}}
	for _, tc := range []struct {
		name   string
		devreq utils.ContainerDevices
		want   bool
	}{
		{"fallback zeros", utils.ContainerDevices{{UUID: "a"}, {UUID: "b"}}, true},
		{"scheduler writes full size", utils.ContainerDevices{{UUID: "a", Usedcores: 32, Usedmem: 16304}}, true},
		{"kubelet split id", utils.ContainerDevices{{UUID: "0000:06:00.0#3"}}, true},
		{"core slice", utils.ContainerDevices{{UUID: "a", Usedcores: 16, Usedmem: 16304}}, false},
		{"memory slice", utils.ContainerDevices{{UUID: "a", Usedcores: 32, Usedmem: 4096}}, false},
		{"one sliced of two", utils.ContainerDevices{{UUID: "a"}, {UUID: "b", Usedcores: 20}}, false},
		{"unknown device", utils.ContainerDevices{{UUID: "z"}}, false},
	} {
		if got := p.isWholeGPU(tc.devreq); got != tc.want {
			t.Errorf("%s: isWholeGPU = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// the kubelet device plugin API requires the server to embed UnimplementedDevicePluginServer
var _ dpm.PluginInterface = (*AMDGPUPlugin)(nil)

func TestMarkNonFunctional(t *testing.T) {
	p := &AMDGPUPlugin{AMDGPUs: map[string]map[string]interface{}{
		"0000:06:00.0": {"card": 1},
		"0000:07:00.0": {"card": 2},
	}}
	devs := []*pluginapi.Device{
		{ID: "0000:06:00.0#0", Health: pluginapi.Healthy},
		{ID: "0000:06:00.0#1", Health: pluginapi.Healthy},
		{ID: "0000:07:00.0#0", Health: pluginapi.Healthy},
		{ID: "0000:08:00.0#0", Health: pluginapi.Healthy},
	}
	p.markNonFunctional(devs, func(card string) bool { return card == "card1" })
	want := []string{pluginapi.Healthy, pluginapi.Healthy, pluginapi.Unhealthy, pluginapi.Unhealthy}
	for i, d := range devs {
		if d.Health != want[i] {
			t.Errorf("%s: health %s, want %s", d.ID, d.Health, want[i])
		}
	}
}

func TestDXGScheduling(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 0
	dir := t.TempDir()
	gpu := map[string]interface{}{"nodeId": -1}
	p := &AMDGPUPlugin{AMDGPUs: map[string]map[string]interface{}{amdgpu.DXGBDF: gpu}, sortedBDFs: []string{amdgpu.DXGBDF}}
	for _, tc := range []struct {
		gfx, queues int64
		slots, unit int
	}{
		{0, 0, 10, 1}, {100300, 0, 10, 2}, {110000, 8, 10, 2}, {120000, 4, 2, 2},
	} {
		gpu["dxg"] = amdgpu.DXGInfo{GFXVersion: tc.gfx, ComputeQueues: tc.queues}
		info := deviceCustomInfo(amdgpu.DXGBDF, dir, gpu)
		if info["cuPerWGP"] != tc.unit || p.cuMaskUnit(amdgpu.DXGBDF+"#0", dir) != tc.unit {
			t.Errorf("gfx %d: inconsistent WGP size: %v", tc.gfx, info)
		}
		if q, ok := info["computeQueues"]; ok != (tc.queues > 0) || (ok && q != tc.queues) {
			t.Errorf("gfx %d: unexpected queues: %v", tc.gfx, info)
		}
		if len(p.kubeletIDs(amdgpu.DXGBDF, gpu)) != tc.slots || p.gpuIndexOfSlot(tc.slots-1) != 0 || p.gpuIndexOfSlot(tc.slots) != -1 {
			t.Errorf("gfx %d: expected %d slots", tc.gfx, tc.slots)
		}
	}
	splitCount = 4
	if got := splitCountFor(dir, gpu); got != 4 {
		t.Errorf("explicit split count = %d, want 4", got)
	}
}

func TestComputeQueues(t *testing.T) {
	dir := "../../../testdata/topo-mi300-cpx/topology/nodes"
	if q, ok := computeQueues(dir, map[string]interface{}{"nodeId": 32}); !ok || q != 24 {
		t.Errorf("computeQueues(node 32) = %d, %v; want 24, true", q, ok)
	}
	if _, ok := computeQueues(dir, map[string]interface{}{"nodeId": 9999}); ok {
		t.Error("missing node should not report compute queues")
	}
}

// gfx12 has only 2 CP pipes for user queues, so it defaults to 2 sharers per
// GPU; an explicit --split_count applies to every GPU.
func TestListerSplitCount(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	dir := t.TempDir()
	for node, gfx := range map[string]string{"1": "120001", "2": "100306", "3": "90402"} {
		if err := os.MkdirAll(filepath.Join(dir, node), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, node, "properties"), []byte("gfx_target_version "+gfx+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	(&AMDGPULister{}).NewPlugin("gpu")
	for node, want := range map[int]int{1: 2, 2: 10, 3: 10, 9: 10} {
		if got := splitCountFor(dir, map[string]interface{}{"nodeId": node}); got != want {
			t.Errorf("default split count on node %d = %d, want %d", node, got, want)
		}
	}
	(&AMDGPULister{SplitCount: 4}).NewPlugin("gpu")
	if got := splitCountFor(dir, map[string]interface{}{"nodeId": 1}); got != 4 {
		t.Errorf("explicit split count on gfx12 = %d, want 4", got)
	}
}

// A whole-GPU request owns the card, so Allocate needs no node lock and
// persists no CU occupancy, and it gets no HSA_CU_MASK: it runs on all of its
// CUs without one. A slice still requires the scheduler's lock.
func TestAllocateWholeGPUSkipsCUCommit(t *testing.T) {
	for _, tc := range []struct {
		name, request string
		wantErr       bool
	}{
		{"scheduler whole gpu", "uuid-a,AMDGPU,16304,32:;", false},
		{"core slice", "uuid-a,AMDGPU,4096,16:;", true},
	} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Annotations: map[string]string{
				utils.BindTimeAnnotations:     "1",
				utils.AssignedNodeAnnotations: "n",
				utils.DeviceBindPhase:         utils.DeviceBindAllocating,
				utils.DeviceToAllocate:        tc.request,
			}},
			Spec:   corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{Name: "c"}}},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
		cs := fake.NewSimpleClientset(node, pod)
		old := utils.KubeClient
		t.Cleanup(func() { utils.KubeClient = old })
		utils.KubeClient = cs
		t.Setenv(utils.NodeNameEnvName, "n")

		p := &AMDGPUPlugin{
			AMDGPUs:              map[string]map[string]interface{}{"0000:06:00.0": {"card": 1, "renderD": 129}},
			amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:06:00.0"},
			amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-1"},
			deviceCache:          []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 32, Devmem: 16304}},
		}
		resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:06:00.0#0"}}},
		})
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: Allocate error = %v, want error %v", tc.name, err, tc.wantErr)
		}
		// A whole GPU loads no hook, so it must not need one on the node.
		if err == nil && len(resp.ContainerResponses[0].Mounts) != 0 {
			t.Errorf("%s: whole-GPU allocation mounts %v", tc.name, resp.ContainerResponses[0].Mounts)
		}
		if err == nil {
			if mask, set := resp.ContainerResponses[0].Envs["HSA_CU_MASK"]; set {
				t.Errorf("%s: whole-GPU allocation sets HSA_CU_MASK = %q, want none", tc.name, mask)
			}
		}
		got, getErr := cs.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
		if getErr != nil {
			t.Fatal(getErr)
		}
		if _, persisted := got.Annotations[utils.CuAllocation]; persisted {
			t.Errorf("%s: CU occupancy persisted without the node lock", tc.name)
		}
	}
}

// A Pod a different scheduler or a second device plugin placed on this
// node's kubelet-reported device ids carries none of HAMi's bind-time
// annotations, so GetPendingPod finds nothing. Allocate must still serve the
// kubelet device ids as a whole GPU instead of failing the Pod.
func TestAllocateWithoutHAMiTrackedPod(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
	cs := fake.NewSimpleClientset(node) // no Pod carries the bind-time annotations
	old := utils.KubeClient
	t.Cleanup(func() { utils.KubeClient = old })
	utils.KubeClient = cs
	t.Setenv(utils.NodeNameEnvName, "n")

	p := &AMDGPUPlugin{
		AMDGPUs:              map[string]map[string]interface{}{"0000:06:00.0": {"card": 1, "renderD": 129}},
		amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:06:00.0"},
		amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-1"},
		deviceCache:          []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 32, Devmem: 16304}},
	}
	resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"uuid-a"}}},
	})
	if err != nil {
		t.Fatalf("Allocate without a HAMi-tracked pod = %v, want the kubelet device ids served as a whole GPU", err)
	}
	if got := len(resp.ContainerResponses); got != 1 {
		t.Fatalf("ContainerResponses = %d, want 1", got)
	}
	if mask, maskSet := resp.ContainerResponses[0].Envs["HSA_CU_MASK"]; maskSet {
		t.Errorf("whole-GPU fallback sets HSA_CU_MASK = %q, want none", mask)
	}
	if got := resp.ContainerResponses[0].Envs["ROCR_VISIBLE_DEVICES"]; got != "GPU-1" {
		t.Errorf("ROCR_VISIBLE_DEVICES = %q, want GPU-1", got)
	}

	// A second container can use DXG without sharing device nodes with KFD.
	p.AMDGPUs[amdgpu.DXGBDF] = map[string]interface{}{"dxg": amdgpu.DXGInfo{}}
	p.amdSMIUUIDToTopology[amdgpu.DXGUUID] = amdgpu.DXGBDF
	p.deviceCache = append(p.deviceCache, &utils.DeviceInfo{ID: amdgpu.DXGUUID, Devcore: 8})
	for _, dir := range []string{"", t.TempDir()} {
		p.cdiSpecDir = dir
		resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIds: []string{"uuid-a"}}, {DevicesIds: []string{amdgpu.DXGUUID}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		kfd, dxg := resp.ContainerResponses[0], resp.ContainerResponses[1]
		if kfd.Envs["ROCR_VISIBLE_DEVICES"] != "GPU-1" || kfd.Envs["HSA_ENABLE_DXG_DETECTION"] != "" || len(kfd.Mounts) != 0 ||
			dxg.Envs["ROCR_VISIBLE_DEVICES"] != "0" || dxg.Envs["HSA_ENABLE_DXG_DETECTION"] != "1" || len(dxg.Mounts) != 3 {
			t.Fatalf("driver settings leaked between containers: %v", resp)
		}
		if dir == "" {
			if len(kfd.Devices) != 3 || kfd.Devices[0].HostPath != "/dev/kfd" || len(dxg.Devices) != 1 || dxg.Devices[0].HostPath != "/dev/dxg" {
				t.Fatalf("wrong device nodes: %v", resp)
			}
		} else if len(kfd.Devices)+len(dxg.Devices) != 0 || len(kfd.CdiDevices) != 1 || len(dxg.CdiDevices) != 1 ||
			kfd.CdiDevices[0].Name != cdiDeviceName(1) || dxg.CdiDevices[0].Name != cdiKind+"=dxg" {
			t.Fatalf("wrong CDI devices: %v", resp)
		}
	}
	_, err = p.Allocate(context.Background(), &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"uuid-a", amdgpu.DXGUUID}}},
	})
	if err == nil || !strings.Contains(err.Error(), "only GPU") {
		t.Fatalf("mixed container: %v", err)
	}
}

// A real error getting the pending pod (API server trouble, not simply no
// bound pod found) must still fail Allocate rather than silently falling
// back, so kubelet retries instead of starting a container without the
// scheduler's intended device.
func TestAllocateFailsOnRealPendingPodError(t *testing.T) {
	cs := fake.NewSimpleClientset() // no Node "n" either: GetAllocatePodByNode errors
	old := utils.KubeClient
	t.Cleanup(func() { utils.KubeClient = old })
	utils.KubeClient = cs
	t.Setenv(utils.NodeNameEnvName, "n")

	p := &AMDGPUPlugin{}
	if _, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"uuid-a"}}},
	}); err == nil {
		t.Fatal("Allocate = nil error on a real pending-pod lookup failure, want it to fail")
	}
}

// The scheduler allocation annotation is not authenticated, so a forged entry
// must not hand a container more memory than its own resource limits request
// (HAMi #3078, #3041). The check runs before the annotation is erased, so a
// rejected allocation leaves the entry in place and marks the pod failed.
func TestAllocateValidatesAnnotationAgainstLimits(t *testing.T) {
	limits := func(kv ...string) corev1.ResourceList {
		rl := corev1.ResourceList{}
		for i := 0; i+1 < len(kv); i += 2 {
			rl[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
		}
		return rl
	}
	for _, tc := range []struct {
		name                string
		request             string
		limits              corev1.ResourceList
		customInfo          map[string]any
		schedulerConfigRef  string
		schedulerConfigYAML string
		wantErr             string
		wantMask            string
		wantMemoryEnv       string
	}{
		{
			// A forged annotation takes the whole card's memory while the
			// container only limits itself to 4096 MiB.
			name:    "forged memory above limit is rejected",
			request: "uuid-a,AMDGPU,16304,0:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			wantErr: "is allocated 16304 MB on device uuid-a but requests 4096 MB",
		},
		{
			// gpucores is a percentage: 100% books all 32 CUs of the card.
			name:    "whole GPU within limits passes",
			request: "uuid-a,AMDGPU,16304,32:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "16304", "amd.com/gpucores", "100"),
		},
		{
			name:          "memory slice within limit passes",
			request:       "uuid-a,AMDGPU,4096,0:;",
			limits:        limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			wantMemoryEnv: "4096m",
		},
		{
			name:    "percentage request rejects memory above its share",
			request: "uuid-a,AMDGPU,12000,32:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem-percentage", "50"),
			wantErr: "is allocated 12000 MB on device uuid-a but requests 8152 MB",
		},
		{
			name:          "percentage request allows memory at its share",
			request:       "uuid-a,AMDGPU,8152,32:;",
			limits:        limits("amd.com/gpu", "1", "amd.com/gpumem-percentage", "50"),
			wantMask:      "0:0-31",
			wantMemoryEnv: "8152m",
		},
		{
			// The annotation carries CUs (32 here), not the 25% request; 25%
			// of the 32-CU card is 8 CUs.
			name:    "CU count above core percentage is rejected",
			request: "uuid-a,AMDGPU,4096,32:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "4096", "amd.com/gpucores", "25"),
			wantErr: "is allocated 32 CUs on device uuid-a but requests 25% of its cores (8 CUs)",
		},
		{
			name:          "CU count at core percentage passes",
			request:       "uuid-a,AMDGPU,4096,8:;",
			limits:        limits("amd.com/gpu", "1", "amd.com/gpumem", "4096", "amd.com/gpucores", "25"),
			wantMask:      "0:0-7",
			wantMemoryEnv: "4096m",
		},
		{
			// 10% of 32 CUs is 3.2, which the scheduler rounds up to a whole
			// WGP of 2 CUs: 4 CUs, not 3.
			name:       "WGP rounding is applied to the core limit",
			request:    "uuid-a,AMDGPU,4096,5:;",
			limits:     limits("amd.com/gpu", "1", "amd.com/gpumem", "4096", "amd.com/gpucores", "10"),
			customInfo: map[string]any{"cuPerWGP": 2},
			wantErr:    "is allocated 5 CUs on device uuid-a but requests 10% of its cores (4 CUs)",
		},
		{
			name:          "WGP-rounded CU count passes",
			request:       "uuid-a,AMDGPU,4096,4:;",
			limits:        limits("amd.com/gpu", "1", "amd.com/gpumem", "4096", "amd.com/gpucores", "10"),
			customInfo:    map[string]any{"cuPerWGP": 2},
			wantMask:      "0:0-3",
			wantMemoryEnv: "4096m",
		},
		{
			// No gpucores limit means the container is entitled to every CU.
			name:          "no core limit allows the whole card's CUs",
			request:       "uuid-a,AMDGPU,4096,32:;",
			limits:        limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			wantMask:      "0:0-31",
			wantMemoryEnv: "4096m",
		},
		{
			// 0 CUs would run without a mask, on every CU of the card.
			name:    "zero cores with a core request is rejected",
			request: "uuid-a,AMDGPU,4096,0:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "4096", "amd.com/gpucores", "25"),
			wantErr: "is allocated 0 CUs on device uuid-a but requests 25% of its cores (8 CUs)",
		},
		{
			name:                "cores above scheduler defaultCores are rejected",
			request:             "uuid-a,AMDGPU,4096,32:;",
			limits:              limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultCores: 50\n",
			wantErr:             "requests 50% of its cores (16 CUs)",
		},
		{
			name:                "core limit wins over scheduler defaultCores",
			request:             "uuid-a,AMDGPU,4096,32:;",
			limits:              limits("amd.com/gpu", "1", "amd.com/gpumem", "4096", "amd.com/gpucores", "100"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultCores: 50\n",
			wantMask:            "0:0-31",
			wantMemoryEnv:       "4096m",
		},
		{
			// Compute sharing takes precedence over defaultCores and books 0 CUs.
			name:                "zero cores with compute sharing pass",
			request:             "uuid-a,AMDGPU,4096,0:;",
			limits:              limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultCores: 50\n  computeSharing: true\n",
			wantMemoryEnv:       "4096m",
		},
		{
			// The container names no memory resource, so the scheduler books
			// amd.defaultMemory from its device ConfigMap.
			name:                "allocation above scheduler defaultMemory is rejected",
			request:             "uuid-a,AMDGPU,16304,0:;",
			limits:              limits("amd.com/gpu", "1"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultMemory: 4096\n",
			wantErr:             "is allocated 16304 MB on device uuid-a but requests 4096 MB",
		},
		{
			name:                "allocation at scheduler defaultMemory passes",
			request:             "uuid-a,AMDGPU,4096,0:;",
			limits:              limits("amd.com/gpu", "1"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultMemory: 4096\n",
			wantMemoryEnv:       "4096m",
		},
		{
			name:                "memory limit wins over scheduler defaultMemory",
			request:             "uuid-a,AMDGPU,8192,0:;",
			limits:              limits("amd.com/gpu", "1", "amd.com/gpumem", "8192"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultMemory: 4096\n",
			wantMemoryEnv:       "8192m",
		},
		{
			// An explicit gpumem: 0 requests the whole card, so defaultMemory
			// does not apply.
			name:                "explicit zero memory ignores scheduler defaultMemory",
			request:             "uuid-a,AMDGPU,16304,0:;",
			limits:              limits("amd.com/gpu", "1", "amd.com/gpumem", "0"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultMemory: 4096\n",
		},
		{
			name:                "zero defaultMemory allows the whole card",
			request:             "uuid-a,AMDGPU,16304,0:;",
			limits:              limits("amd.com/gpu", "1"),
			schedulerConfigRef:  "kube-system/hami-scheduler-device",
			schedulerConfigYAML: "amd:\n  defaultMemory: 0\n",
		},
		{
			// A missing ConfigMap must not fail Allocate; the container
			// stays unbounded.
			name:               "missing scheduler config does not reject",
			request:            "uuid-a,AMDGPU,16304,0:;",
			limits:             limits("amd.com/gpu", "1"),
			schedulerConfigRef: "kube-system/hami-scheduler-device",
		},
		{
			// DecodeContainerDevices accepts negative numbers; they must not
			// slip under the greater-than limit check.
			name:    "negative memory allocation is rejected",
			request: "uuid-a,AMDGPU,-1,0:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "16304", "amd.com/gpucores", "32"),
			wantErr: "invalid allocation",
		},
		{
			// Zero memory reads as a whole GPU without a limit.
			name:    "zero memory allocation is rejected",
			request: "uuid-a,AMDGPU,0,0:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			wantErr: "invalid allocation",
		},
		{
			name:    "more devices than requested is rejected",
			request: "uuid-a,AMDGPU,4096,0:uuid-a,AMDGPU,4096,0:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			wantErr: "device count mismatch",
		},
		{
			name:    "malformed annotation is rejected",
			request: "uuid-a,AMDGPU,x,0:;",
			limits:  limits("amd.com/gpu", "1", "amd.com/gpumem", "4096"),
			wantErr: "parse device memory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Annotations: map[string]string{
					utils.BindTimeAnnotations:     "1",
					utils.AssignedNodeAnnotations: "n",
					utils.DeviceBindPhase:         utils.DeviceBindAllocating,
					utils.DeviceToAllocate:        tc.request,
				}},
				Spec: corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{
					Name: "c", Resources: corev1.ResourceRequirements{Limits: tc.limits},
				}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
				utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
			}}}
			cs := fake.NewSimpleClientset(node, pod)
			if tc.schedulerConfigYAML != "" {
				cm := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "hami-scheduler-device", Namespace: "kube-system"},
					Data:       map[string]string{"device-config.yaml": tc.schedulerConfigYAML},
				}
				if _, err := cs.CoreV1().ConfigMaps("kube-system").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			old := utils.KubeClient
			t.Cleanup(func() { utils.KubeClient = old })
			utils.KubeClient = cs
			t.Setenv(utils.NodeNameEnvName, "n")

			p := &AMDGPUPlugin{
				AMDGPUs:               map[string]map[string]interface{}{"0000:06:00.0": {"card": 1, "renderD": 129}},
				amdSMIUUIDToTopology:  map[string]string{"uuid-a": "0000:06:00.0"},
				amdSMIUUIDToROCrUUID:  map[string]string{"uuid-a": "GPU-1"},
				bdfToROCrUUID:         map[string]string{"0000:06:00.0": "GPU-1"},
				deviceCache:           []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 32, Devmem: 16304, CustomInfo: tc.customInfo}},
				schedulerDeviceConfig: tc.schedulerConfigRef,
			}
			resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
				ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:06:00.0#0"}}},
			})
			got, getErr := cs.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
			if getErr != nil {
				t.Fatal(getErr)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Allocate error = %v, want it to contain %q", err, tc.wantErr)
				}
				if got.Annotations[utils.DeviceBindPhase] != utils.DeviceBindFailed {
					t.Errorf("%s = %q, want %q", utils.DeviceBindPhase, got.Annotations[utils.DeviceBindPhase], utils.DeviceBindFailed)
				}
				if got.Annotations[utils.DeviceToAllocate] != tc.request {
					t.Errorf("%s = %q after rejection, want the annotation untouched at %q", utils.DeviceToAllocate, got.Annotations[utils.DeviceToAllocate], tc.request)
				}
				if len(resp.ContainerResponses) != 0 {
					t.Errorf("ContainerResponses = %d on rejection, want 0", len(resp.ContainerResponses))
				}
				return
			}
			if err != nil {
				t.Fatalf("Allocate = %v, want success", err)
			}
			if len(resp.ContainerResponses) != 1 {
				t.Fatalf("ContainerResponses = %d, want 1", len(resp.ContainerResponses))
			}
			envs := resp.ContainerResponses[0].Envs
			if mask, set := envs["HSA_CU_MASK"]; tc.wantMask == "" {
				if set {
					t.Errorf("HSA_CU_MASK = %q, want none", mask)
				}
			} else if mask != tc.wantMask {
				t.Errorf("HSA_CU_MASK = %q, want %q", mask, tc.wantMask)
			}
			if tc.wantMemoryEnv != "" && envs["HIP_DEVICE_MEMORY_LIMIT_0"] != tc.wantMemoryEnv {
				t.Errorf("HIP_DEVICE_MEMORY_LIMIT_0 = %q, want %q", envs["HIP_DEVICE_MEMORY_LIMIT_0"], tc.wantMemoryEnv)
			}
		})
	}
}

func TestIsSchedulableTopologyKey(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	wholeGPU := map[string]interface{}{"devID": "0000:05:00.0", "computePartitionType": "spx", "memoryPartitionType": "nps1"}
	qpxParent := map[string]interface{}{"devID": "0000:15:00.0", "computePartitionType": "qpx", "memoryPartitionType": "nps1"}
	noPartition := map[string]interface{}{"devID": "0000:75:00.0", "computePartitionType": "", "memoryPartitionType": ""}
	xcp := map[string]interface{}{"devID": "0000:15:00.0", "computePartitionType": "qpx", "memoryPartitionType": "nps1"}
	qpxNoXCP := map[string]interface{}{"devID": "0000:25:00.0", "computePartitionType": "qpx", "memoryPartitionType": "nps1"}
	partitions := xcpParents(map[string]map[string]interface{}{
		"0000:05:00.0": wholeGPU, "0000:15:00.0": qpxParent, "amdgpu_xcp_30": xcp,
		"0000:75:00.0": noPartition, "0000:25:00.0": qpxNoXCP,
	})
	if !(&AMDGPUPlugin{operatingMode: "partition"}).isSchedulableTopologyKey("0000:25:00.0", qpxNoXCP, partitions) {
		t.Error("partition mode: QPX GPU whose kernel exposes no XCP nodes should register whole")
	}

	cu := &AMDGPUPlugin{operatingMode: "cu"}
	if !cu.isSchedulableTopologyKey("0000:05:00.0", wholeGPU, partitions) {
		t.Error("cu mode: SPX whole GPU should be schedulable")
	}
	if !cu.isSchedulableTopologyKey("0000:15:00.0", qpxParent, partitions) {
		t.Error("cu mode: QPX whole GPU should be schedulable (CU slicing over the whole GPU)")
	}
	if cu.isSchedulableTopologyKey("amdgpu_xcp_30", xcp, partitions) {
		t.Error("cu mode: XCP partition must not register")
	}
	if !cu.isSchedulableTopologyKey("0000:75:00.0", noPartition, partitions) {
		t.Error("cu mode: GPU without partition support should be schedulable")
	}

	partition := &AMDGPUPlugin{operatingMode: "partition"}
	if !partition.isSchedulableTopologyKey("0000:05:00.0", wholeGPU, partitions) {
		t.Error("partition mode: SPX whole GPU (1 partition) should register as a hard device")
	}
	if partition.isSchedulableTopologyKey("0000:15:00.0", qpxParent, partitions) {
		t.Error("partition mode: QPX whole GPU is replaced by its XCP partitions")
	}
	if !partition.isSchedulableTopologyKey("amdgpu_xcp_30", xcp, partitions) {
		t.Error("partition mode: XCP partition should register")
	}
	if !partition.isSchedulableTopologyKey("0000:75:00.0", noPartition, partitions) {
		t.Error("partition mode: GPU without partitions has no hard form but still registers soft")
	}
}

// The scheduler (registerHardEntry) and kubelet (kubeletIDs) views must agree:
// a hard entry is exactly one kubelet device, a soft one splitCount slots.
func TestKubeletAndSchedulerViewsAgree(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	devices := map[string]map[string]interface{}{
		"amdgpu_xcp_30": {"computePartitionType": "cpx"},
		"0000:05:00.0":  {"computePartitionType": "spx"},
		"0000:75:00.0":  {"computePartitionType": ""},
		// an SR-IOV VF reports a type but cannot change it
		"0000:83:00.0": {"computePartitionType": "spx", "computePartitionFixed": true},
	}
	for _, mode := range []string{"cu", "partition"} {
		p := &AMDGPUPlugin{operatingMode: mode}
		for key, data := range devices {
			info := &utils.DeviceInfo{ID: "uuid", Count: int32(splitCount)}
			hard := p.registerHardEntry(data, info)
			ids := p.kubeletIDs(key, data)
			if int32(len(ids)) != info.Count {
				t.Errorf("%s %s: scheduler Count=%d, kubelet ids=%v", mode, key, info.Count, ids)
			}
			wantHard := mode == "partition" && data["computePartitionType"] != "" && data["computePartitionFixed"] != true
			if hard != wantHard {
				t.Errorf("%s %s: hard=%v, want %v", mode, key, hard, wantHard)
			}
			if hard && (ids[0] != key+"#"+info.Mode || info.ID != "uuid") {
				t.Errorf("%s %s: hard ids kubelet=%v scheduler=%s", mode, key, ids, info.ID)
			}
		}
	}
}

func TestEchoPreferred(t *testing.T) {
	got := echoPreferred([]string{"a#0", "a#1", "b#0"}, []string{"a#1"}, 2)
	if strings.Join(got, ",") != "a#1,a#0" {
		t.Fatalf("echoPreferred = %v, want [a#1 a#0]", got)
	}
}

func TestStripPartitionModeSuffix(t *testing.T) {
	for id, want := range map[string]string{
		"GPU-466450b96fbde849#cpx":             "GPU-466450b96fbde849",
		"GPU-466450b96fbde849#spx":             "GPU-466450b96fbde849",
		"GPU-466450b96fbde849#tpx":             "GPU-466450b96fbde849",
		"GPU-466450b96fbde849":                 "GPU-466450b96fbde849",
		"GPU-466450b96fbde849#0":               "GPU-466450b96fbde849#0",
		"8eff74b5-0000-1000-801b-b56457addd1b": "8eff74b5-0000-1000-801b-b56457addd1b",
	} {
		if got := stripPartitionModeSuffix(id); got != want {
			t.Errorf("stripPartitionModeSuffix(%q) = %q, want %q", id, got, want)
		}
	}
}

// hasAMDGPU mirrors the amdgpu package gate: real hardware required.
func hasAMDGPU() bool {
	vendorFiles, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/vendor")
	for _, vendorFile := range vendorFiles {
		b, err := os.ReadFile(vendorFile)
		if err == nil && strings.TrimSpace(string(b)) == "0x1002" {
			return true
		}
	}
	return false
}

func TestRocmModeRegistrationOnHardware(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	if !hasAMDGPU() {
		t.Skip("no AMD GPU on this machine")
	}
	p := &AMDGPUPlugin{}
	devices := p.getAPIDevices()
	if len(devices) == 0 {
		t.Fatal("rocm mode registered no devices on a machine with an AMD GPU")
	}
	for _, d := range devices {
		if d.ID == "" {
			t.Errorf("device with empty ID: %+v", d)
		}
		if d.Mode != "" {
			t.Errorf("rocm mode device %s has Mode=%q, want empty", d.ID, d.Mode)
		}
		if d.Count != int32(splitCount) {
			t.Errorf("device %s Count=%d, want %d", d.ID, d.Count, splitCount)
		}
		t.Logf("registered: %s (count=%d, CUs=%d, mem=%dMiB, type=%s)", d.ID, d.Count, d.Devcore, d.Devmem, d.Type)
	}
}

type amdsmiGolden struct {
	UUID string `json:"uuid"`
	Type string `json:"type"`
}

func loadAmdsmiGolden(t *testing.T, path string) map[string]amdsmiGolden {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	golden := map[string]amdsmiGolden{}
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	return golden
}

// flexibleInt tolerates the amd-smi JSON quirk of "" for header fields on
// resource-only rows.
type flexibleInt int

func (f *flexibleInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.Atoi(s)
	*f = flexibleInt(v)
	return err
}

// loadPartitionProfilesGolden parses a raw amd-smi partition -g capture into
// PartitionProfile. Profile rows carry the header fields; the following rows
// only detail other resource types (DECODER/DMA/JPEG) and are skipped.
func loadPartitionProfilesGolden(t *testing.T, path string) []amdsmi.PartitionProfile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		PartitionProfiles []struct {
			ProfileIndex      flexibleInt `json:"profile_index"`
			MemoryCaps        string      `json:"memory_partition_caps"`
			AcceleratorType   string      `json:"accelerator_type"`
			NumPartitions     flexibleInt `json:"num_partitions"`
			ResourceType      string      `json:"resource_type"`
			ResourceInstances flexibleInt `json:"resource_instances"`
		} `json:"partition_profiles"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	profiles := []amdsmi.PartitionProfile{}
	for _, row := range raw.PartitionProfiles {
		if row.AcceleratorType == "" {
			continue
		}
		profiles = append(profiles, amdsmi.PartitionProfile{
			ProfileIndex:    int(row.ProfileIndex),
			Type:            strings.TrimSuffix(row.AcceleratorType, "*"),
			MemoryCaps:      row.MemoryCaps,
			NumPartitions:   int(row.NumPartitions),
			XCCPerPartition: int(row.ResourceInstances),
		})
	}
	return profiles
}

func TestPartitionProfilesFromFixture(t *testing.T) {
	profiles := loadPartitionProfilesGolden(t, "../../../testdata/amdsmi-partition-g3-mi355x.json")
	want := []amdsmi.PartitionProfile{
		{ProfileIndex: 0, Type: "SPX", MemoryCaps: "NPS1", NumPartitions: 1, XCCPerPartition: 8},
		{ProfileIndex: 1, Type: "DPX", MemoryCaps: "NPS1,NPS2", NumPartitions: 2, XCCPerPartition: 4},
		{ProfileIndex: 2, Type: "QPX", MemoryCaps: "NPS1", NumPartitions: 4, XCCPerPartition: 2},
		{ProfileIndex: 3, Type: "CPX", MemoryCaps: "NPS1", NumPartitions: 8, XCCPerPartition: 1},
	}
	if len(profiles) != len(want) {
		t.Fatalf("parsed %d profiles, want %d: %+v", len(profiles), len(want), profiles)
	}
	for i := range want {
		if profiles[i] != want[i] {
			t.Errorf("profile[%d] = %+v, want %+v", i, profiles[i], want[i])
		}
	}
}

// fixtureBDF converts the topology spelling (0000:75:00:0) to the PCI
// spelling (0000:75:00.0) used as the amdsmi fixture key.
func fixtureBDF(bdf string) string {
	if i := strings.LastIndex(bdf, ":"); i >= 0 {
		return bdf[:i] + "." + bdf[i+1:]
	}
	return bdf
}

// loadMemoryPartitionGolden reads the raw amd-smi partition -m capture; the
// file is gpu_id-keyed, so it can only confirm uniformity, not per-BDF values.
func loadMemoryPartitionGolden(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		MemoryPartition []struct {
			GPUID   int    `json:"gpu_id"`
			Current string `json:"current_memory_partition"`
		} `json:"memory_partition"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	parts := make([]string, len(raw.MemoryPartition))
	for _, g := range raw.MemoryPartition {
		parts[g.GPUID] = strings.ToLower(g.Current)
	}
	return parts
}

// TestRegistrationFromFixture drives the full registration flow against the
// captured MI355X sysfs tree (kernel 6.8.0-136) with an injected AMD SMI
// golden, so it runs on machines without GPUs or AMD SMI. On this kernel the
// XCP render minors are absent from KFD topology, so discovery yields only
// the 8 whole-GPU entries. cu mode registers them as soft devices (Count 10,
// unsuffixed); partition mode registers one hard #spx device per GPU
// (Count 1). XCP partition registration on this kernel is impossible by
// construction; it appears on kernels whose KFD topology exposes XCP nodes.
func TestRegistrationFromFixture(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	stubCapacity(t)
	root := "../../../testdata/sysfs-mi355x-spx/sys"
	golden := loadAmdsmiGolden(t, "../../../testdata/amdsmi-mi355x.json")
	memoryPartitions := loadMemoryPartitionGolden(t, "../../../testdata/amdsmi-partition-m-mi355x.json")
	for i, partition := range memoryPartitions {
		if partition != "nps1" {
			t.Fatalf("fixture GPU %d memory partition %q, want nps1", i, partition)
		}
	}
	profiles := loadPartitionProfilesGolden(t, "../../../testdata/amdsmi-partition-g3-mi355x.json")
	profileBDFs := map[string]bool{}

	newPlugin := func(mode string) *AMDGPUPlugin {
		p := NewAMDGPUPlugin(
			WithSysfsRoot(root),
			WithAmdSMI(
				func(bdfs []string) (map[string]string, error) {
					uuidByBDF := map[string]string{}
					for _, bdf := range bdfs {
						if entry, ok := golden[fixtureBDF(bdf)]; ok {
							uuidByBDF[bdf] = entry.UUID
						}
					}
					return uuidByBDF, nil
				},
				func(bdfs []string) (map[string]string, error) {
					namesByBDF := map[string]string{}
					for _, bdf := range bdfs {
						if entry, ok := golden[fixtureBDF(bdf)]; ok {
							namesByBDF[bdf] = entry.Type
						}
					}
					return namesByBDF, nil
				},
				func(bdfs []string) (map[string]string, error) {
					partitionsByBDF := map[string]string{}
					for _, bdf := range bdfs {
						partitionsByBDF[bdf] = memoryPartitions[0]
					}
					return partitionsByBDF, nil
				},
			),
			WithAMDSPartitionProfiles(func(bdfs []string) (map[string][]amdsmi.PartitionProfile, error) {
				profilesByBDF := map[string][]amdsmi.PartitionProfile{}
				for _, bdf := range bdfs {
					profileBDFs[bdf] = true
					profilesByBDF[bdf] = profiles
				}
				return profilesByBDF, nil
			}),
		)
		p.operatingMode = mode
		return p
	}

	cu := newPlugin("cu")
	cuDevices := cu.getAPIDevices()
	if len(cuDevices) != 8 {
		t.Fatalf("cu mode: registered %d devices, want 8: %+v", len(cuDevices), cuDevices)
	}
	for _, d := range cuDevices {
		if d.Count != int32(splitCount) || d.Mode != "" || strings.Contains(d.ID, "#") {
			t.Fatalf("cu mode device = %+v, want Count=%d, Mode empty, unsuffixed ID", d, splitCount)
		}
	}

	partition := newPlugin("partition")
	partitionDevices := partition.getAPIDevices()
	if len(partitionDevices) != 8 {
		t.Fatalf("partition mode: registered %d devices, want 8: %+v", len(partitionDevices), partitionDevices)
	}
	for i, d := range partitionDevices {
		// Same ID as cu mode, so Pods allocated before a mode switch still match.
		if d.Count != 1 || d.Mode != "spx" || d.ID != cuDevices[i].ID {
			t.Fatalf("partition mode device = %+v, want Count=1, Mode=spx, ID %s", d, cuDevices[i].ID)
		}
	}

	for key, deviceData := range cu.AMDGPUs {
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			t.Error("XCP entries must not reach registration on this kernel")
		}
		if cpt, _ := deviceData["computePartitionType"].(string); cpt != "spx" {
			t.Errorf("%s: computePartitionType %q, want spx", key, cpt)
		}
		if mpt, _ := deviceData["memoryPartitionType"].(string); mpt != "nps1" {
			t.Errorf("%s: memoryPartitionType %q, want nps1 from amd-smi", key, mpt)
		}
	}
	if len(profileBDFs) != 8 {
		t.Errorf("partition-profile lookup consulted %d BDFs, want 8: %v", len(profileBDFs), profileBDFs)
	}
}

func TestDeviceDataFromROCrUUID(t *testing.T) {
	p := &AMDGPUPlugin{
		AMDGPUs: map[string]map[string]interface{}{
			"amdgpu_xcp_30": {"card": 8, "renderD": 136},
		},
		rocrUUIDToTopology: map[string]string{
			"GPU-466450b96fbde849": "amdgpu_xcp_30",
		},
	}

	for _, uuid := range []string{"GPU-466450b96fbde849", "GPU-466450b96fbde849#cpx"} {
		device, err := p.deviceDataFromAllocationUUID(uuid)
		if err != nil {
			t.Fatalf("resolve ROCr UUID %q: %v", uuid, err)
		}
		if device["card"] != 8 {
			t.Fatalf("resolved device = %#v, want card 8", device)
		}
		rocrUUID, err := p.rocrUUIDFromAllocationUUID(uuid)
		if err != nil {
			t.Fatalf("resolve ROCr UUID %q: %v", uuid, err)
		}
		if rocrUUID != "GPU-466450b96fbde849" {
			t.Fatalf("rocrUUID = %q, want passthrough of the partition ID", rocrUUID)
		}
	}
}
func TestPartitionCapableBDFs(t *testing.T) {
	got := partitionCapableBDFs(map[string]map[string]interface{}{
		"0000:05:00.0":  {"devID": "0000:05:00.0", "computePartitionType": "spx"},
		"0000:06:00.0":  {"devID": "0000:06:00.0", "computePartitionType": ""},
		"amdgpu_xcp_30": {"devID": "0000:05:00.0", "computePartitionType": "spx"},
	})
	if len(got) != 1 || got[0] != "0000:05:00.0" {
		t.Fatalf("partitionCapableBDFs = %v, want only the partitioned whole GPU", got)
	}
}

func TestDevicesForResource(t *testing.T) {
	spx := []*pluginapi.Device{{ID: "a#0"}}
	qpx := []*pluginapi.Device{{ID: "b#qpx"}}
	byType := map[string][]*pluginapi.Device{"spx_nps1": spx, "qpx_nps1": qpx}
	if got := devicesForResource(byType, "qpx_nps1"); len(got) != 1 || got[0].ID != "b#qpx" {
		t.Fatalf("partition resource = %v", got)
	}
	if got := devicesForResource(byType, "gpu"); len(got) != 2 {
		t.Fatalf("single strategy on a mixed node = %v, want every device", got)
	}
}

// ROCr renumbers devices in ROCR_VISIBLE_DEVICES order and HSA_CU_MASK
// indexes the renumbered list, so both must follow the request order. When
// every GPU of the container is sliced, each gets its own indexed entry; a
// whole GPU takes no entry, so the mask of the sliced GPU keeps its own index,
// and the whole GPU still records every CU it holds.
func TestAllocateMultiGPUMaskOrder(t *testing.T) {
	for _, tc := range []struct {
		name, request, wantMask string
		// devcoreB is the CU count of uuid-b: 4 makes the 2 requested CUs a
		// slice, 2 makes the same request the whole GPU.
		devcoreB int32
	}{
		{"two slices", "uuid-b,AMDGPU,512,2:uuid-a,AMDGPU,8192,32:;", "0:0-1;1:0-31", 4},
		{"whole gpu and slice", "uuid-b,AMDGPU,512,2:uuid-a,AMDGPU,8192,32:;", "1:0-31", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Annotations: map[string]string{
					utils.BindTimeAnnotations:     "1",
					utils.AssignedNodeAnnotations: "n",
					utils.DeviceBindPhase:         utils.DeviceBindAllocating,
					utils.DeviceToAllocate:        tc.request,
				}},
				Spec:   corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{Name: "c"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
				utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
			}}}
			cs := fake.NewSimpleClientset(node, pod)
			old := utils.KubeClient
			t.Cleanup(func() { utils.KubeClient = old })
			utils.KubeClient = cs
			t.Setenv(utils.NodeNameEnvName, "n")

			p := &AMDGPUPlugin{
				AMDGPUs: map[string]map[string]interface{}{
					"0000:08:00.0": {"card": 1, "renderD": 128},
					"0000:0a:00.0": {"card": 2, "renderD": 130},
				},
				amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0", "uuid-b": "0000:0a:00.0"},
				amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-a", "uuid-b": "GPU-b"},
				deviceCache: []*utils.DeviceInfo{
					{ID: "uuid-a", Devcore: 64, Devmem: 16304},
					{ID: "uuid-b", Devcore: tc.devcoreB, Devmem: 512},
				},
			}
			resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
				ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:0a:00.0#0", "0000:08:00.0#0"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			envs := resp.ContainerResponses[0].Envs
			for k, want := range map[string]string{
				"ROCR_VISIBLE_DEVICES": "GPU-b,GPU-a",
				"HSA_CU_MASK":          tc.wantMask,
				"HIP_VISIBLE_DEVICES":  "0,1",
			} {
				if envs[k] != want {
					t.Errorf("%s = %q, want %q", k, envs[k], want)
				}
			}
			got, err := cs.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"uuid-a":"0-31","uuid-b":"0-1"}`; got.Annotations[utils.CuAllocation] != want {
				t.Errorf("%s = %q, want %q", utils.CuAllocation, got.Annotations[utils.CuAllocation], want)
			}
		})
	}
}

// An APU reports KFD unique_id 0, so ROCr has no UUID for it and only the
// index among the container's GPUs, in render node order, names it.
func TestRocrVisibleListIndexFallback(t *testing.T) {
	for _, tc := range []struct {
		uuids  []string
		minors []int
		want   string
	}{
		{[]string{"GPU-a", "GPU-b"}, []int{128, 130}, "GPU-a,GPU-b"},
		{[]string{"", "GPU-a"}, []int{130, 128}, "1,GPU-a"},
		{[]string{"GPU-a", ""}, []int{128, 130}, "GPU-a,1"},
		{[]string{""}, []int{130}, "0"},
	} {
		if got := rocrVisibleList(tc.uuids, tc.minors); got != tc.want {
			t.Errorf("rocrVisibleList(%v, %v) = %q, want %q", tc.uuids, tc.minors, got, tc.want)
		}
	}
	p := &AMDGPUPlugin{amdSMIUUIDToROCrUUID: map[string]string{"apu": ""}}
	if got, err := p.rocrUUIDFromAllocationUUID("apu"); err != nil || got != "" {
		t.Errorf("known GPU without ROCr UUID = %q, %v; want empty, nil", got, err)
	}
	if _, err := p.rocrUUIDFromAllocationUUID("missing"); err == nil {
		t.Error("unknown GPU must still fail")
	}
}

func TestCUMaskUnit(t *testing.T) {
	dir := t.TempDir()
	for node, gfx := range map[string]string{"1": "120001", "2": "100306", "3": "90402"} {
		if err := os.MkdirAll(filepath.Join(dir, node), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, node, "properties"), []byte("gfx_target_version "+gfx+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := &AMDGPUPlugin{
		AMDGPUs: map[string]map[string]interface{}{
			"rdna4": {"nodeId": 1}, "rdna2-apu": {"nodeId": 2}, "cdna3": {"nodeId": 3},
		},
		amdSMIUUIDToTopology: map[string]string{"a": "rdna4", "b": "rdna2-apu", "c": "cdna3"},
	}
	for uuid, want := range map[string]int{"a": 2, "b": 2, "c": 1, "unknown": 1} {
		if got := p.cuMaskUnit(uuid, dir); got != want {
			t.Errorf("cuMaskUnit(%s) = %d, want %d", uuid, got, want)
		}
	}
}

// libamvgpu caps each container-local device by HIP_DEVICE_MEMORY_LIMIT_<i>;
// one shared limit capped every GPU of a multi-GPU slice at the first's size.
func TestAllocatePerGPUMemoryLimit(t *testing.T) {
	envs := allocateTwoGPUSlice(t)
	for k, want := range map[string]string{"HIP_DEVICE_MEMORY_LIMIT_0": "4096m", "HIP_DEVICE_MEMORY_LIMIT_1": "16304m"} {
		if envs[k] != want {
			t.Errorf("%s = %q, want %q", k, envs[k], want)
		}
	}
	if v, ok := envs["HIP_OVERSUBSCRIBE"]; ok {
		t.Errorf("HIP_OVERSUBSCRIBE = %q without memory scaling", v)
	}
}

// Containers may mount the same /tmp, so each one names its own shared region.
func TestAllocateSharedRegion(t *testing.T) {
	want := "/tmp/hipdevshr-uid-c.cache"
	if got := allocateTwoGPUSlice(t)["HIP_DEVICE_MEMORY_SHARED_CACHE"]; got != want {
		t.Errorf("HIP_DEVICE_MEMORY_SHARED_CACHE = %q, want %q", got, want)
	}
}

// Above 1 the registered memory is scaled and pods get managed memory.
func TestAllocateOversubscribe(t *testing.T) {
	old := memoryScaling
	t.Cleanup(func() { memoryScaling = old })
	memoryScaling = 1.5
	if got := allocateTwoGPUSlice(t)["HIP_OVERSUBSCRIBE"]; got != "true" {
		t.Errorf("HIP_OVERSUBSCRIBE = %q, want true", got)
	}
}

func allocateTwoGPUSlice(t *testing.T) map[string]string {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "uid", Annotations: map[string]string{
			utils.BindTimeAnnotations:     "1",
			utils.AssignedNodeAnnotations: "n",
			utils.DeviceBindPhase:         utils.DeviceBindAllocating,
			utils.DeviceToAllocate:        "uuid-b,AMDGPU,4096,1:uuid-a,AMDGPU,16304,32:;",
		}},
		Spec:   corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{Name: "c"}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
		utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
	}}}
	cs := fake.NewSimpleClientset(node, pod)
	old := utils.KubeClient
	t.Cleanup(func() { utils.KubeClient = old })
	utils.KubeClient = cs
	t.Setenv(utils.NodeNameEnvName, "n")

	p := &AMDGPUPlugin{
		AMDGPUs: map[string]map[string]interface{}{
			"0000:08:00.0": {"card": 1, "renderD": 128},
			"0000:0a:00.0": {"card": 2, "renderD": 130},
		},
		amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0", "uuid-b": "0000:0a:00.0"},
		amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-a", "uuid-b": "GPU-b"},
		deviceCache: []*utils.DeviceInfo{
			{ID: "uuid-a", Devcore: 64, Devmem: 16304},
			{ID: "uuid-b", Devcore: 2, Devmem: 4096},
		},
	}
	resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:0a:00.0#0", "0000:08:00.0#0"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := resp.ContainerResponses[0].Mounts; len(m) != 1 || m[0].ContainerPath != "/usr/local/vgpu/libamvgpu.so" {
		t.Errorf("sliced allocation mounts %v, want the hook", m)
	}
	return resp.ContainerResponses[0].Envs
}

// LIBHIP_LOG_LEVEL reaches only the pods that load libamvgpu, and only when set.
func TestAllocateHipLogLevel(t *testing.T) {
	for _, tc := range []struct {
		level int
		want  string
	}{{0, ""}, {3, "3"}} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Annotations: map[string]string{
				utils.BindTimeAnnotations:     "1",
				utils.AssignedNodeAnnotations: "n",
				utils.DeviceBindPhase:         utils.DeviceBindAllocating,
				utils.DeviceToAllocate:        "uuid-a,AMDGPU,4096,8:;",
			}},
			Spec:   corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{Name: "c"}}},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
			utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
		}}}
		old := utils.KubeClient
		utils.KubeClient = fake.NewSimpleClientset(node, pod)
		t.Setenv(utils.NodeNameEnvName, "n")

		p := &AMDGPUPlugin{
			AMDGPUs:              map[string]map[string]interface{}{"0000:08:00.0": {"card": 1, "renderD": 128}},
			amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0"},
			amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-a"},
			deviceCache:          []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 32, Devmem: 16304}},
		}
		WithHipLogLevel(tc.level)(p)
		resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:08:00.0#0"}}},
		})
		utils.KubeClient = old
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.ContainerResponses[0].Envs["LIBHIP_LOG_LEVEL"]; got != tc.want {
			t.Errorf("level %d: LIBHIP_LOG_LEVEL = %q, want %q", tc.level, got, tc.want)
		}
	}
}

// The scheduler rounds core requests by the published cuPerWGP, so it must
// match what Allocate uses.
func TestDeviceCustomInfo(t *testing.T) {
	dir := t.TempDir()
	for node, props := range map[string]string{"1": "gfx_target_version 120001\nnum_cp_queues 4\n", "2": "gfx_target_version 90402\n"} {
		if err := os.MkdirAll(filepath.Join(dir, node), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, node, "properties"), []byte(props), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rdna := deviceCustomInfo("0000:08:00.0", dir, map[string]interface{}{"nodeId": 1})
	if rdna["cuPerWGP"] != 2 || rdna["computeQueues"] != int64(4) || rdna["pciBDF"] != "0000:08:00.0" {
		t.Errorf("RDNA custominfo = %v", rdna)
	}
	if cdna := deviceCustomInfo("0000:0A:00.0", dir, map[string]interface{}{"nodeId": 2}); cdna["cuPerWGP"] != 1 || cdna["pciBDF"] != "0000:0a:00.0" {
		t.Errorf("CDNA custominfo = %v", cdna)
	}
}

// Each GPU of a multi-GPU slice gets its own dmem region capped at its own
// share, not the first GPU's.
func TestApplyDmemCapPerGPU(t *testing.T) {
	root := t.TempDir()
	pod := dmem.PodCgroupPath(root, "u-1", corev1.PodQOSBestEffort)
	if err := os.MkdirAll(pod, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"cgroup.controllers": "cpu memory dmem\n",
		"dmem.capacity":      "drm/0000:08:00.0/vram 17095983104\ndrm/0000:0a:00.0/vram 4294967296\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := &AMDGPUPlugin{
		dmemCgroupRoot: root,
		AMDGPUs: map[string]map[string]interface{}{
			"0000:08:00.0": {"devID": "0000:08:00:0"},
			"0000:0a:00.0": {"devID": "0000:0a:00:0"},
		},
		amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0", "uuid-b": "0000:0a:00.0"},
	}
	for _, tc := range []struct {
		d    utils.ContainerDevice
		want string
	}{
		{utils.ContainerDevice{UUID: "uuid-b", Usedmem: 1024}, "drm/0000:0a:00.0/vram 1073741824\n"},
		{utils.ContainerDevice{UUID: "uuid-a", Usedmem: 8192}, "drm/0000:08:00.0/vram 8589934592\n"},
	} {
		p.applyDmemCap("ns", "p", "u-1", corev1.PodQOSBestEffort, tc.d)
		// cgroupfs applies each write to its region; a plain file keeps the last.
		if got, _ := os.ReadFile(filepath.Join(pod, "dmem.max")); string(got) != tc.want {
			t.Errorf("dmem.max after %s = %q, want %q", tc.d.UUID, got, tc.want)
		}
	}
}

// The dmem cap is on the pod cgroup, so it must cover every container of the pod.
func TestAllocateCapsDmemAtThePodTotal(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	for _, tc := range []struct {
		name, allocation string
		inits            []corev1.Container
		ctrs, wantMiB    int
	}{
		{"two apps", "uuid-a,AMDGPU,4096,10:;uuid-a,AMDGPU,2048,10:;", nil, 2, 6144},
		{"init larger than app", "uuid-a,AMDGPU,8192,10:;uuid-a,AMDGPU,2048,10:;", []corev1.Container{{Name: "i"}}, 1, 8192},
		{"sidecar and app", "uuid-a,AMDGPU,1024,10:;uuid-a,AMDGPU,2048,10:;", []corev1.Container{{Name: "s", RestartPolicy: &always}}, 1, 3072},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "u-1", Annotations: map[string]string{
					utils.BindTimeAnnotations:     "1",
					utils.AssignedNodeAnnotations: "n",
					utils.DeviceBindPhase:         utils.DeviceBindAllocating,
					utils.DeviceToAllocate:        tc.allocation,
					utils.DeviceAllocation:        tc.allocation,
				}},
				Spec:   corev1.PodSpec{NodeName: "n", InitContainers: tc.inits},
				Status: corev1.PodStatus{Phase: corev1.PodPending, QOSClass: corev1.PodQOSBestEffort},
			}
			for i := range tc.ctrs {
				pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "c" + strconv.Itoa(i)})
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
				utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
			}}}
			old := utils.KubeClient
			t.Cleanup(func() { utils.KubeClient = old })
			utils.KubeClient = fake.NewSimpleClientset(node, pod)
			t.Setenv(utils.NodeNameEnvName, "n")

			root := t.TempDir()
			cgroup := dmem.PodCgroupPath(root, "u-1", corev1.PodQOSBestEffort)
			if err := os.MkdirAll(cgroup, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{"cgroup.controllers": "dmem\n", "dmem.capacity": "drm/0000:08:00.0/vram 17095983104\n"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			p := &AMDGPUPlugin{
				dmemEnabled:          true,
				dmemCgroupRoot:       root,
				AMDGPUs:              map[string]map[string]interface{}{"0000:08:00.0": {"card": 1, "renderD": 128, "devID": "0000:08:00:0"}},
				amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0"},
				amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-a"},
				deviceCache:          []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 64, Devmem: 16304}},
			}
			want := "drm/0000:08:00.0/vram " + strconv.Itoa(tc.wantMiB<<20) + "\n"
			for i := range tc.ctrs + len(tc.inits) {
				if _, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
					ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:08:00.0#0"}}},
				}); err != nil {
					t.Fatal(err)
				}
				// The cap is written in the background.
				var got []byte
				for range 200 {
					if got, _ = os.ReadFile(filepath.Join(cgroup, "dmem.max")); string(got) == want {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if string(got) != want {
					t.Fatalf("dmem.max after container %d = %q, want %q", i, got, want)
				}
				_ = os.Remove(filepath.Join(cgroup, "dmem.max"))
			}
		})
	}
}

// A memory-only slice, as the HAMi scheduler's compute sharing sends it,
// holds no CUs and gets no HSA_CU_MASK entry: it runs on every CU of its GPU,
// also when another pod holds them all. A core slice in the same container
// keeps its own mask, indexed among the container's GPUs.
func TestAllocateMemoryOnlySliceHoldsNoCUs(t *testing.T) {
	for _, tc := range []struct {
		name, request, wantMask string
	}{
		{"memory only", "uuid-a,AMDGPU,4096,0:;", ""},
		{"with a core slice", "uuid-b,AMDGPU,256,2:uuid-a,AMDGPU,4096,0:;", "0:0-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Annotations: map[string]string{
					utils.BindTimeAnnotations:     "1",
					utils.AssignedNodeAnnotations: "n",
					utils.DeviceBindPhase:         utils.DeviceBindAllocating,
					utils.DeviceToAllocate:        tc.request,
				}},
				Spec:   corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{Name: "c"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			holder := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "holder", Namespace: "ns", Annotations: map[string]string{
					utils.CuAllocation: `{"uuid-a":"0-63"}`,
				}},
				Spec:   corev1.PodSpec{NodeName: "n"},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
				utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
			}}}
			cs := fake.NewSimpleClientset(node, pod, holder)
			old := utils.KubeClient
			t.Cleanup(func() { utils.KubeClient = old })
			utils.KubeClient = cs
			t.Setenv(utils.NodeNameEnvName, "n")

			p := &AMDGPUPlugin{
				AMDGPUs: map[string]map[string]interface{}{
					"0000:08:00.0": {"card": 1, "renderD": 128},
					"0000:0a:00.0": {"card": 2, "renderD": 130},
				},
				amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0", "uuid-b": "0000:0a:00.0"},
				amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-a", "uuid-b": "GPU-b"},
				deviceCache: []*utils.DeviceInfo{
					{ID: "uuid-a", Devcore: 64, Devmem: 16304},
					{ID: "uuid-b", Devcore: 2, Devmem: 512},
				},
			}
			ids := []string{"0000:08:00.0#0"}
			if strings.HasPrefix(tc.request, "uuid-b") {
				ids = []string{"0000:0a:00.0#0", "0000:08:00.0#0"}
			}
			resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
				ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: ids}},
			})
			if err != nil {
				t.Fatal(err)
			}
			envs := resp.ContainerResponses[0].Envs
			if mask, set := envs["HSA_CU_MASK"]; mask != tc.wantMask || set != (tc.wantMask != "") {
				t.Errorf("HSA_CU_MASK = %q (set %v), want %q", mask, set, tc.wantMask)
			}
			if got := envs["HIP_DEVICE_MEMORY_LIMIT_"+strconv.Itoa(len(ids)-1)]; got != "4096m" {
				t.Errorf("memory limit of the memory-only GPU = %q, want 4096m", got)
			}
			got, err := cs.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if cu := got.Annotations[utils.CuAllocation]; strings.Contains(cu, "uuid-a") {
				t.Errorf("memory-only slice holds CUs %s", cu)
			}
		})
	}
}

// Discovery swaps the device maps every 30s while Allocate, ListAndWatch and
// the dmem goroutines read them; run with -race.
func TestPublishWhileReading(t *testing.T) {
	p := &AMDGPUPlugin{}
	gpus := map[string]map[string]interface{}{"0000:08:00.0": {"card": 1, "renderD": 128}}
	ids := map[string]string{"uuid-a": "0000:08:00.0"}
	cache := []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 64}}
	p.publish(gpus, ids, map[string]string{"uuid-a": "GPU-a"}, map[string]string{"0000:08:00.0": "GPU-a"}, nil, nil, cache)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			p.publish(gpus, ids, map[string]string{"uuid-a": "GPU-a"}, map[string]string{"0000:08:00.0": "GPU-a"}, nil, nil, cache)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			_, _ = p.deviceDataFromAllocationUUID("uuid-a")
			_, _ = p.rocrUUIDFromAllocationUUID("0000:08:00.0#1")
			_ = p.lookupDevice("uuid-a")
			p.markNonFunctional([]*pluginapi.Device{{ID: "0000:08:00.0#0"}}, func(string) bool { return true })
		}
	}()
	wg.Wait()
}

func TestKubeletDevices(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 3
	gpus := map[string]map[string]interface{}{
		"a": {"numaNode": 0, "nodeId": 1, "computePartitionType": "spx", "memoryPartitionType": "nps1"},
		"b": {"numaNode": 1, "nodeId": 2, "computePartitionType": "cpx", "memoryPartitionType": "nps4"},
	}
	if got := len((&AMDGPUPlugin{operatingMode: "cu"}).kubeletDevices(gpus, true, "gpu")); got != 6 {
		t.Errorf("homogeneous node lists %d devices, want 6", got)
	}
	devs := (&AMDGPUPlugin{operatingMode: "cu"}).kubeletDevices(gpus, false, "cpx_nps4")
	if len(devs) != 3 || !strings.HasPrefix(devs[0].ID, "b#") || devs[0].Topology.Nodes[0].ID != 1 {
		t.Errorf("cpx_nps4 resource lists %v, want the 3 slots of b on NUMA 1", devs)
	}
}

func TestKubeletDevicesWithoutNUMANode(t *testing.T) {
	gpus := map[string]map[string]interface{}{
		"a": {"numaNode": -1, "nodeId": 1, "computePartitionType": "", "memoryPartitionType": ""},
	}
	devs := (&AMDGPUPlugin{operatingMode: "cu"}).kubeletDevices(gpus, true, "gpu")
	if len(devs) == 0 {
		t.Fatal("no devices listed")
	}
	for _, d := range devs {
		if d.Topology != nil {
			t.Fatalf("%s has topology %v, want none for NUMA node -1", d.ID, d.Topology)
		}
	}
}

// A GPU whose partition cannot change (an SR-IOV VF) groups with the plain
// "gpu" resource, so the mixed naming strategy still lists its devices.
func TestKubeletDevicesFixedPartition(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 3
	gpus := map[string]map[string]interface{}{
		"a": {"numaNode": 0, "nodeId": 1, "computePartitionType": "spx", "memoryPartitionType": "nps1", "computePartitionFixed": true},
	}
	if !amdgpu.IsHomogeneous(gpus) || len(amdgpu.UniquePartitionConfigCount(gpus)) != 0 {
		t.Fatal("a fixed-partition GPU must not count as a partition type")
	}
	if got := len((&AMDGPUPlugin{operatingMode: "cu"}).kubeletDevices(gpus, true, "")); got != 3 {
		t.Errorf("VF lists %d devices under the gpu resource, want 3", got)
	}
}

// fakeListAndWatch fails every send after the first okSends.
type fakeListAndWatch struct {
	grpc.ServerStream
	ctx     context.Context
	okSends int
	sends   int
	sent    []*pluginapi.ListAndWatchResponse
}

func (f *fakeListAndWatch) Send(r *pluginapi.ListAndWatchResponse) error {
	f.sent = append(f.sent, r)
	f.sends++
	if f.sends > f.okSends {
		return errors.New("transport closed")
	}
	return nil
}
func (f *fakeListAndWatch) Context() context.Context { return f.ctx }

// A stream must end when kubelet goes away or a send fails; a stale one
// would keep taking the heartbeats meant for kubelet's new stream.
func TestServeDevicesEndsWithTheStream(t *testing.T) {
	devs := []*pluginapi.Device{{ID: "a#0"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &AMDGPUPlugin{Heartbeat: make(chan bool)}
	if err := p.serveDevices(&fakeListAndWatch{ctx: ctx, okSends: 1}, devs, func(string) bool { return true }); err != nil {
		t.Errorf("closed stream: err = %v, want nil", err)
	}

	beat := make(chan bool, 1)
	beat <- true
	p = &AMDGPUPlugin{Heartbeat: beat}
	done := make(chan error, 1)
	go func() {
		done <- p.serveDevices(&fakeListAndWatch{ctx: context.Background(), okSends: 1}, devs, func(string) bool { return true })
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("failed send: err = nil, want it returned")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveDevices kept running after a failed send")
	}
}

// A GPU whose capacity cannot be read has no CU or VRAM count; registering
// it would fail every slice on it and the CU rebuild for the whole node.
func TestGetAPIDevicesSkipsGPUWithoutCapacity(t *testing.T) {
	if _, err := os.Stat("/sys/module/amdgpu/drivers/"); err != nil {
		t.Skip("no amdgpu driver")
	}
	defer func(f func(string) (amdgpu.DeviceCapacity, error)) { getDeviceCapacity = f }(getDeviceCapacity)
	getDeviceCapacity = func(string) (amdgpu.DeviceCapacity, error) {
		return amdgpu.DeviceCapacity{}, errors.New("ioctl failed")
	}
	p := &AMDGPUPlugin{}
	if devs := p.getAPIDevices(); len(devs) != 0 {
		t.Errorf("registered %d GPUs without capacity, want none", len(devs))
	}
}

// A failed read after a good one keeps the GPU with its last capacity.
func TestDeviceCapacityReusesTheLastRead(t *testing.T) {
	defer func(f func(string) (amdgpu.DeviceCapacity, error)) { getDeviceCapacity = f }(getDeviceCapacity)
	fail := false
	getDeviceCapacity = func(string) (amdgpu.DeviceCapacity, error) {
		if fail {
			return amdgpu.DeviceCapacity{}, errors.New("open /dev/dri/card1: permission denied")
		}
		return amdgpu.DeviceCapacity{VRAMMiB: 16304, CUCount: 32}, nil
	}
	p := &AMDGPUPlugin{}
	if _, err := p.deviceCapacity("0000:07:00.0", 2); err != nil {
		t.Fatal(err)
	}
	fail = true
	got, err := p.deviceCapacity("0000:07:00.0", 2)
	if err != nil || got.VRAMMiB != 16304 || got.CUCount != 32 {
		t.Fatalf("got %+v, %v; want the last capacity", got, err)
	}
	if _, err := p.deviceCapacity("0000:08:00.0", 3); err == nil {
		t.Fatal("a GPU never read must still fail")
	}
}

// A short read failure keeps the GPU healthy, one that stays does not.
func TestUnreadableGPUTurnsUnhealthy(t *testing.T) {
	defer func(f func(string) (amdgpu.DeviceCapacity, error)) { getDeviceCapacity = f }(getDeviceCapacity)
	fail := false
	getDeviceCapacity = func(string) (amdgpu.DeviceCapacity, error) {
		if fail {
			return amdgpu.DeviceCapacity{}, errors.New("open /dev/dri/card1: no such device")
		}
		return amdgpu.DeviceCapacity{VRAMMiB: 16304, CUCount: 32}, nil
	}
	ids := func(bdfs []string) (map[string]string, error) {
		out := map[string]string{}
		for _, bdf := range bdfs {
			out[bdf] = "uuid-" + bdf
		}
		return out, nil
	}
	p := NewAMDGPUPlugin(WithSysfsRoot(mi355xRoot), WithAmdSMI(ids, ids, ids),
		WithAMDSPartitionProfiles(func([]string) (map[string][]amdsmi.PartitionProfile, error) { return nil, nil }))
	for i, tc := range []struct{ fail, healthy bool }{
		{false, true}, {true, true}, {true, true}, {true, false}, {true, false}, {false, true},
	} {
		fail = tc.fail
		devices := p.getAPIDevices()
		if len(devices) != 8 {
			t.Fatalf("discovery %d registered %d GPUs, want 8", i, len(devices))
		}
		for _, d := range devices {
			if d.Health != tc.healthy {
				t.Errorf("discovery %d: %s health = %v, want %v", i, d.ID, d.Health, tc.healthy)
			}
		}
	}
}

func TestHealthyCapacity(t *testing.T) {
	got := healthyCapacity([]*utils.DeviceInfo{
		{Health: true, Devmem: 16304, Devcore: 32},
		{Health: false, Devmem: 16304, Devcore: 32},
		{Health: true, Devmem: 8000, Devcore: 20},
	})
	mem, cores := got[gpuMemResource], got[gpuCoresResource]
	if mem.Value() != 24304 || cores.Value() != 200 {
		t.Fatalf("got mem=%v cores=%v, want 24304 and 200 (unhealthy GPU excluded)", mem.Value(), cores.Value())
	}
}

func TestClearRegistration(t *testing.T) {
	old := utils.KubeClient
	t.Cleanup(func() { utils.KubeClient = old })
	t.Setenv(utils.NodeNameEnvName, "n")
	get := func(cs *fake.Clientset) (string, bool) {
		n, err := cs.CoreV1().Nodes().Get(context.Background(), "n", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		v, ok := n.Annotations[registerAnnosKey]
		return v, ok
	}

	// A registration left by an earlier run is emptied.
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{registerAnnosKey: `[{"id":"gone"}]`}}})
	utils.KubeClient = cs
	if err := ClearRegistration(); err != nil {
		t.Fatal(err)
	}
	if v, ok := get(cs); !ok || strings.TrimSpace(v) != "[]" {
		t.Fatalf("registration = %q (present %v), want []", v, ok)
	}

	// A node that never registered is not touched.
	cs = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}})
	utils.KubeClient = cs
	if err := ClearRegistration(); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(cs); ok {
		t.Fatal("an unregistered node got a registration annotation")
	}
}

func TestScaledMemory(t *testing.T) {
	old := memoryScaling
	t.Cleanup(func() { memoryScaling = old })
	for _, tc := range []struct {
		scale float64
		mib   int32
		want  int32
	}{{1, 16304, 16304}, {1.5, 16304, 24456}, {4, 196608, 786432}, {0.5, 16304, 8152}} {
		memoryScaling = tc.scale
		if got := scaledMemory(tc.mib); got != tc.want {
			t.Errorf("scale %v of %d MiB = %d, want %d", tc.scale, tc.mib, got, tc.want)
		}
	}
}

// A regular init container exits before the app containers start, so they
// may reuse its CUs: kubelet allocates every container up front, and the
// HAMi scheduler counts only the larger phase (Project-HAMi/amd-device-plugin#266).
// A sidecar keeps running, so its CUs are not reused.
func TestAllocateInitContainerCUs(t *testing.T) {
	sidecar := corev1.ContainerRestartPolicyAlways
	for _, tc := range []struct {
		name                  string
		restart               *corev1.ContainerRestartPolicy
		wantInit, wantApp     string
		wantUnion, wantSteady string
	}{
		{"regular init", nil, "0:32-63", "0:32-47", "32-63", "32-47"},
		{"sidecar", &sidecar, "0:32-63", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The sidecar holds 32-63 for the pod's lifetime, so the app
			// container needs 16 CUs of its own and finds none.
			const appCores = 16
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "uid-p", Annotations: map[string]string{
					utils.BindTimeAnnotations:     "1",
					utils.AssignedNodeAnnotations: "n",
					utils.DeviceBindPhase:         utils.DeviceBindAllocating,
					utils.DeviceToAllocate:        "uuid-a,AMDGPU,8192,32:;uuid-a,AMDGPU,2048," + strconv.Itoa(appCores) + ":;",
				}},
				Spec: corev1.PodSpec{
					NodeName:       "n",
					InitContainers: []corev1.Container{{Name: "init", RestartPolicy: tc.restart}},
					Containers:     []corev1.Container{{Name: "app"}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			holder := makeCUPod("holder", corev1.PodRunning, `{"uuid-a":"0-31"}`)
			holder.UID = "uid-holder"
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
				utils.NodeLockKey: time.Now().Format(time.RFC3339) + ",ns,p",
			}}}
			cs := fake.NewSimpleClientset(node, pod, &holder)
			old := utils.KubeClient
			t.Cleanup(func() { utils.KubeClient = old })
			utils.KubeClient = cs
			t.Setenv(utils.NodeNameEnvName, "n")

			p := &AMDGPUPlugin{
				AMDGPUs:              map[string]map[string]interface{}{"0000:08:00.0": {"card": 1, "renderD": 128}},
				amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:08:00.0"},
				amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-a"},
				deviceCache:          []*utils.DeviceInfo{{ID: "uuid-a", Devcore: 64, Devmem: 16304}},
			}
			// kubelet calls Allocate once per container, init containers first.
			var masks []string
			var lastErr error
			for range 2 {
				resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
					ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"0000:08:00.0#0"}}},
				})
				if err != nil {
					lastErr = err
					break
				}
				masks = append(masks, resp.ContainerResponses[0].Envs["HSA_CU_MASK"])
			}
			if tc.wantApp == "" {
				if lastErr == nil || !strings.Contains(lastErr.Error(), "insufficient free CUs") {
					t.Fatalf("app container beside a sidecar: err = %v, masks %v; want insufficient free CUs", lastErr, masks)
				}
				if len(masks) != 1 || masks[0] != tc.wantInit {
					t.Fatalf("sidecar mask = %v, want %s", masks, tc.wantInit)
				}
				return
			}
			if lastErr != nil {
				t.Fatalf("Allocate: %v", lastErr)
			}
			if masks[0] != tc.wantInit || masks[1] != tc.wantApp {
				t.Fatalf("masks = %v, want init %s, app %s", masks, tc.wantInit, tc.wantApp)
			}
			got, err := cs.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if a := got.Annotations[utils.CuAllocation]; a != `{"uuid-a":"`+tc.wantUnion+`"}` {
				t.Errorf("%s = %s, want %s", utils.CuAllocation, a, tc.wantUnion)
			}
			if a := got.Annotations[utils.CuAllocationSteady]; a != `{"uuid-a":"`+tc.wantSteady+`"}` {
				t.Errorf("%s = %s, want %s", utils.CuAllocationSteady, a, tc.wantSteady)
			}

			// Other pods see the init CUs until the init container succeeds.
			others := []corev1.Pod{holder, *got}
			occupied, err := p.buildCUAllocations(others)
			if err != nil {
				t.Fatal(err)
			}
			assertAllocationWord(t, occupied, "uuid-a", ^uint64(0))
			others[1].Status.InitContainerStatuses = []corev1.ContainerStatus{{
				Name: "init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}}
			occupied, err = p.buildCUAllocations(others)
			if err != nil {
				t.Fatal(err)
			}
			assertAllocationWord(t, occupied, "uuid-a", 0x0000ffffffffffff)
		})
	}
}

// A pod allocated by an older plugin has no steady annotation; all of its
// CUs keep counting.
func TestBuildCUAllocationsWithoutSteadyAnnotation(t *testing.T) {
	p := &AMDGPUPlugin{deviceCache: []*utils.DeviceInfo{{ID: "node~gpu0", Devcore: 8}}}
	pod := makeCUPod("old", corev1.PodRunning, `{"node~gpu0":"0-3"}`)
	pod.Spec.InitContainers = []corev1.Container{{Name: "init"}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
	}}
	occupied, err := p.buildCUAllocations([]corev1.Pod{pod})
	if err != nil {
		t.Fatal(err)
	}
	assertAllocationWord(t, occupied, "node~gpu0", 0x0f)

	pod.Annotations[utils.CuAllocationSteady] = `{}`
	occupied, err = p.buildCUAllocations([]corev1.Pod{pod})
	if err != nil {
		t.Fatal(err)
	}
	if a := occupied["node~gpu0"]; len(a) != 0 && a[0] != 0 {
		t.Fatalf("init-only pod after its init succeeded holds %#x", a[0])
	}
}
