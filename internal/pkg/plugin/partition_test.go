package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/allocator"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdgpu"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdsmi"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const mi355xRoot = "../../../testdata/sysfs-mi355x-spx/sys"

type failingPolicy struct{}

func (failingPolicy) Init([]*allocator.Device, string) error { return nil }
func (failingPolicy) Allocate([]string, []string, int) ([]string, error) {
	return nil, errors.New("unknown device id")
}

func TestGetPreferredAllocationEchoesOnAllocatorError(t *testing.T) {
	p := &AMDGPUPlugin{devAllocator: failingPolicy{}}
	resp, err := p.GetPreferredAllocation(context.Background(), &pluginapi.PreferredAllocationRequest{
		ContainerRequests: []*pluginapi.ContainerPreferredAllocationRequest{{
			AvailableDeviceIDs:   []string{"a#0", "a#1"},
			MustIncludeDeviceIDs: []string{"a#1"},
			AllocationSize:       2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.ContainerResponses[0].DeviceIDs; strings.Join(got, ",") != "a#1,a#0" {
		t.Fatalf("DeviceIDs = %v, want [a#1 a#0]", got)
	}
}

func TestNewAMDGPUPluginReadsEnv(t *testing.T) {
	t.Setenv("OPERATING_MODE", "partition")
	t.Setenv("COMPUTE_PARTITION", "qpx")
	if p := NewAMDGPUPlugin(); p.operatingMode != "partition" || p.computePartition != "qpx" {
		t.Fatalf("mode=%q partition=%q", p.operatingMode, p.computePartition)
	}
}

func TestResolveUpstreamAMDGPUIndex(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	p := &AMDGPUPlugin{
		AMDGPUs: map[string]map[string]interface{}{
			"0000:05:00.0": {"card": 1},
			"0000:15:00.0": {"card": 2},
		},
		sortedBDFs:           []string{"0000:05:00.0", "0000:15:00.0", "0000:25:00.0"},
		bdfToROCrUUID:        map[string]string{"0000:05:00.0": "GPU-a", "0000:15:00.0": "GPU-b"},
		amdSMIUUIDToTopology: map[string]string{},
		amdSMIUUIDToROCrUUID: map[string]string{},
		rocrUUIDToTopology:   map[string]string{"GPU-gone": "amdgpu_xcp_9"},
	}
	second := fmt.Sprintf("node-AMDGPU-%d", splitCount+1)
	if d, err := p.deviceDataFromAllocationUUID(second); err != nil || d["card"] != 2 {
		t.Fatalf("device for %s = %v, %v; want card 2", second, d, err)
	}
	if r, err := p.rocrUUIDFromAllocationUUID(second); err != nil || r != "GPU-b" {
		t.Fatalf("ROCr UUID for %s = %q, %v; want GPU-b", second, r, err)
	}
	for _, id := range []string{fmt.Sprintf("node-AMDGPU-%d", 2*splitCount), fmt.Sprintf("node-AMDGPU-%d", 3*splitCount), "node-AMDGPU-x", "GPU-gone", "plain"} {
		if _, err := p.deviceDataFromAllocationUUID(id); err == nil {
			t.Errorf("deviceDataFromAllocationUUID(%q) resolved, want an error", id)
		}
	}
	for _, id := range []string{fmt.Sprintf("node-AMDGPU-%d", 2*splitCount), "node-AMDGPU-x"} {
		if _, err := p.rocrUUIDFromAllocationUUID(id); err == nil {
			t.Errorf("rocrUUIDFromAllocationUUID(%q) resolved, want an error", id)
		}
	}
}

func TestRegistrationWithoutAMDSMI(t *testing.T) {
	fail := func([]string) (map[string]string, error) { return nil, errors.New("amdsmi down") }
	p := NewAMDGPUPlugin(WithSysfsRoot(mi355xRoot), WithAmdSMI(fail, fail, fail),
		WithAMDSPartitionProfiles(func([]string) (map[string][]amdsmi.PartitionProfile, error) {
			return nil, errors.New("amdsmi down")
		}))
	if got := p.getAPIDevices(); len(got) != 0 {
		t.Fatalf("registered %d devices without AMD SMI UUIDs, want 0", len(got))
	}
}

// xcpFixture adds a KFD node for amdgpu_xcp_0 (renderD129, parent
// 0000:75:00.0) to a copy of the MI355X tree, like a kernel exposing XCPs.
func xcpFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(mi355xRoot)); err != nil {
		t.Fatal(err)
	}
	nodes := filepath.Join(root, "class/kfd/kfd/topology/nodes")
	props, err := os.ReadFile(filepath.Join(nodes, "8", "properties"))
	if err != nil {
		t.Fatal(err)
	}
	xcp := strings.Replace(string(props), "drm_render_minor 128", "drm_render_minor 129", 1)
	xcp = strings.Replace(xcp, "unique_id 637966063454657373", "unique_id 42", 1)
	if err := os.MkdirAll(filepath.Join(nodes, "16"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodes, "16", "properties"), []byte(xcp), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestXCPRegistrationReplacesParent(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	golden := loadAmdsmiGolden(t, "../../../testdata/amdsmi-mi355x.json")
	lookup := func(field func(amdsmiGolden) string) func([]string) (map[string]string, error) {
		return func(bdfs []string) (map[string]string, error) {
			out := map[string]string{}
			for _, bdf := range bdfs {
				if entry, ok := golden[fixtureBDF(bdf)]; ok {
					out[bdf] = field(entry)
				}
			}
			return out, nil
		}
	}
	profiles := []amdsmi.PartitionProfile{{Type: "SPX", NumPartitions: 1}, {Type: "QPX", NumPartitions: 4}}
	newPlugin := func(mode string) *AMDGPUPlugin {
		p := NewAMDGPUPlugin(WithSysfsRoot(xcpFixture(t)),
			WithAmdSMI(lookup(func(g amdsmiGolden) string { return g.UUID }),
				lookup(func(g amdsmiGolden) string { return g.Type }),
				lookup(func(amdsmiGolden) string { return "nps1" })),
			WithAMDSPartitionProfiles(func(bdfs []string) (map[string][]amdsmi.PartitionProfile, error) {
				out := map[string][]amdsmi.PartitionProfile{}
				for _, bdf := range bdfs {
					out[bdf] = profiles
				}
				return out, nil
			}))
		p.operatingMode = mode
		return p
	}

	stubCapacity(t)
	devices := newPlugin("partition").getAPIDevices()
	if len(devices) != 8 {
		t.Fatalf("partition mode registered %d devices, want 7 GPUs + 1 XCP: %+v", len(devices), devices)
	}
	var xcp *utils.DeviceInfo
	for _, d := range devices {
		if d.CustomInfo["pciBDF"] == "0000:75:00.0" {
			if xcp != nil {
				t.Fatal("parent 0000:75:00.0 registered alongside its XCP")
			}
			xcp = d
		}
		if bdf, _ := d.CustomInfo["pciBDF"].(string); strings.Count(bdf, ":") != 2 {
			t.Errorf("pciBDF %q is not the standard domain:bus:dev.fn spelling", bdf)
		}
	}
	if xcp == nil || !strings.HasPrefix(xcp.ID, "GPU-") || xcp.Mode != "spx" || xcp.Count != 1 {
		t.Fatalf("XCP entry = %+v, want hard GPU-<id> with Mode spx and Count 1", xcp)
	}
	if xcp.CustomInfo["partitionProfile"] != "spx_nps1" {
		t.Errorf("XCP partitionProfile = %v, want spx_nps1", xcp.CustomInfo["partitionProfile"])
	}

	// cu mode never registers XCPs; the parent stays a whole soft GPU.
	for _, d := range newPlugin("cu").getAPIDevices() {
		if d.Mode != "" || d.Count != int32(splitCount) {
			t.Errorf("cu mode device = %+v, want soft", d)
		}
	}
}

// Without a HAMi-tracked pod Allocate gets kubelet's own "<key>#<type>" ids.
func TestAllocatePartitionWithoutHAMiTrackedPod(t *testing.T) {
	old := utils.KubeClient
	t.Cleanup(func() { utils.KubeClient = old })
	utils.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}})
	t.Setenv(utils.NodeNameEnvName, "n")
	p := &AMDGPUPlugin{
		operatingMode: "partition",
		AMDGPUs: map[string]map[string]interface{}{
			"0000:06:00.0": {"card": 1, "renderD": 129},
			"amdgpu_xcp_1": {"card": 2, "renderD": 130},
		},
		amdSMIUUIDToTopology: map[string]string{"uuid-a": "0000:06:00.0"},
		amdSMIUUIDToROCrUUID: map[string]string{"uuid-a": "GPU-1"},
		rocrUUIDToTopology:   map[string]string{"GPU-2": "amdgpu_xcp_1"},
		bdfToROCrUUID:        map[string]string{"0000:06:00.0": "GPU-1", "amdgpu_xcp_1": "GPU-2"},
		deviceCache: []*utils.DeviceInfo{
			{ID: "uuid-a", Devcore: 32, Devmem: 16304, CustomInfo: map[string]any{"pciBDF": "0000:06:00.0"}},
			{ID: "GPU-2", Devcore: 8, Devmem: 4076, CustomInfo: map[string]any{"pciBDF": "0000:75:00.0"}},
		},
	}
	for id, want := range map[string][2]string{
		"0000:06:00.0#spx": {"GPU-1", "0:0-31"},
		"amdgpu_xcp_1#cpx": {"GPU-2", "0:0-7"},
	} {
		resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{id}}},
		})
		if err != nil {
			t.Errorf("%s: %v", id, err)
			continue
		}
		envs := resp.ContainerResponses[0].Envs
		if got := [2]string{envs["ROCR_VISIBLE_DEVICES"], envs["HSA_CU_MASK"]}; got != want {
			t.Errorf("%s: ROCR_VISIBLE_DEVICES and HSA_CU_MASK = %v, want %v", id, got, want)
		}
	}
}

func wholeGPUCount() int {
	n := 0
	for key := range amdgpu.GetAMDGPUs() {
		if !strings.HasPrefix(key, "amdgpu_xcp_") {
			n++
		}
	}
	return n
}

// hardwareSlots is what kubelet should see on this host: splitCount slots
// per GPU, except one hard device per partition-capable GPU in partition
// mode (no XCP partitions exposed in KFD on the test hosts).
func hardwareSlots(mode string) int {
	n := 0
	for key, d := range amdgpu.GetAMDGPUs() {
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			continue
		}
		if t, _ := d["computePartitionType"].(string); mode == "partition" && t != "" && d["computePartitionFixed"] != true {
			n++
		} else {
			n += splitCount
		}
	}
	return n
}

// GPUs without a compute partition type stay soft in both modes; partition
// capable GPUs register as one hard device in partition mode.
func TestListAndWatchOnHardware(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	if !hasAMDGPU() {
		t.Skip("no AMD GPU")
	}
	for _, mode := range []string{"cu", "partition"} {
		p := &AMDGPUPlugin{operatingMode: mode, Heartbeat: make(chan bool), signal: make(chan os.Signal, 1)}
		s := &fakeListAndWatch{ctx: context.Background(), okSends: 1 << 30}
		done := make(chan error)
		go func() { done <- p.ListAndWatch(&pluginapi.Empty{}, s) }()
		p.Heartbeat <- true
		p.signal <- syscall.SIGTERM
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(s.sent) != 2 {
			t.Fatalf("%s: %d sends, want initial + heartbeat", mode, len(s.sent))
		}
		want := hardwareSlots(mode)
		for _, r := range s.sent {
			if len(r.Devices) != want {
				t.Fatalf("%s: published %d devices, want %d", mode, len(r.Devices), want)
			}
		}
		if got := len(p.getDevices()); got != want {
			t.Fatalf("%s: allocator got %d devices, kubelet %d", mode, got, want)
		}
	}
}

// Start on a real GPU with a fake API server: the node annotation picks the
// mode, the partition flip fails harmlessly on a part without profiles, and
// the register annotation carries the soft GPU.
func TestStartOnHardware(t *testing.T) {
	defer func(n int) { splitCount = n }(splitCount)
	splitCount = 10 // these tests pin one slot count for every GPU
	if !hasAMDGPU() {
		t.Skip("no AMD GPU")
	}
	for annotation, wantMode := range map[string]string{"partition": "partition", "Partition": "cu"} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Annotations: map[string]string{
			operatingModeAnnotation:    annotation,
			computePartitionAnnotation: "qpx",
		}}}
		old := utils.KubeClient
		cs := fake.NewSimpleClientset(node)
		utils.KubeClient = cs
		t.Setenv(utils.NodeNameEnvName, "gpu-node")

		p := NewAMDGPUPlugin(WithAllocator(allocator.NewBestEffortPolicy()))
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		utils.KubeClient = old

		if p.operatingMode != wantMode || p.computePartition != "qpx" {
			t.Fatalf("annotation %q: mode=%q partition=%q", annotation, p.operatingMode, p.computePartition)
		}
		patched, err := cs.CoreV1().Nodes().Get(context.Background(), "gpu-node", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var registered []utils.DeviceInfo
		if err := json.Unmarshal([]byte(patched.Annotations[registerAnnosKey]), &registered); err != nil {
			t.Fatalf("register annotation %q: %v", patched.Annotations[registerAnnosKey], err)
		}
		if len(registered) != wholeGPUCount() {
			t.Fatalf("registered %d devices, want %d", len(registered), wholeGPUCount())
		}
		for _, d := range registered {
			hard := d.Mode != ""
			if hard != (wantMode == "partition" && d.CustomInfo["partitionProfiles"] != nil) || (hard && (d.Count != 1 || strings.Contains(d.ID, "#"))) ||
				(!hard && d.Count != int32(splitCount)) || strings.Count(d.CustomInfo["pciBDF"].(string), ":") != 2 {
				t.Errorf("mode %s registered %+v, want soft GPUs (hard partitions in partition mode) with a standard pciBDF", wantMode, d)
			}
		}
	}
}

func TestNumPartitionsForUnknownType(t *testing.T) {
	if n := numPartitionsForMode([]amdsmi.PartitionProfile{{Type: "SPX", NumPartitions: 1}}, "tpx"); n != 1 {
		t.Fatalf("unknown type = %d partitions, want 1", n)
	}
}

// A GPU whose KFD unique_id is 0 (APU without a Device Serial Number) is
// still registered; Allocate names it by its container-local index.
func TestRegistrationByROCrIndex(t *testing.T) {
	stubCapacity(t)
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(mi355xRoot)); err != nil {
		t.Fatal(err)
	}
	props := filepath.Join(root, "class/kfd/kfd/topology/nodes/8/properties")
	b, err := os.ReadFile(props)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(props, []byte(strings.Replace(string(b), "unique_id 637966063454657373", "unique_id 0", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	uuid := func(bdfs []string) (map[string]string, error) {
		out := map[string]string{}
		for _, bdf := range bdfs {
			out[bdf] = "uuid-" + bdf
		}
		return out, nil
	}
	p := NewAMDGPUPlugin(WithSysfsRoot(root), WithAmdSMI(uuid, uuid, uuid),
		WithAMDSPartitionProfiles(func([]string) (map[string][]amdsmi.PartitionProfile, error) { return nil, nil }))
	p.getAPIDevices()
	if rocr, ok := p.bdfToROCrUUID["0000:75:00.0"]; !ok || rocr != "" {
		t.Fatalf("ROCr id for the unique_id 0 GPU = %q, %v; want registered with no UUID", rocr, ok)
	}
}

func TestStartWithoutNode(t *testing.T) {
	if !hasAMDGPU() {
		t.Skip("no AMD GPU")
	}
	old := utils.KubeClient
	utils.KubeClient = fake.NewSimpleClientset()
	defer func() { utils.KubeClient = old }()
	t.Setenv(utils.NodeNameEnvName, "missing")
	p := NewAMDGPUPlugin(WithAllocator(allocator.NewBestEffortPolicy()))
	if err := p.Start(); err == nil {
		t.Fatal("Start without a node object succeeded, want the register error")
	}
	if p.operatingMode != "cu" {
		t.Fatalf("mode = %q, want the cu default", p.operatingMode)
	}
}

// GPUs can publish different slot counts (2 on gfx12, 10 otherwise), so an
// upstream flat slot index must walk the per-GPU counts, not divide.
func TestGPUIndexOfSlotMixedCounts(t *testing.T) {
	root := t.TempDir()
	for node, gfx := range map[string]string{"1": "120001", "2": "90402"} {
		dir := filepath.Join(root, "class/kfd/kfd/topology/nodes", node)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "properties"), []byte("gfx_target_version "+gfx+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := &AMDGPUPlugin{
		sysfsRoot:  root,
		sortedBDFs: []string{"gfx12", "cdna"},
		AMDGPUs:    map[string]map[string]interface{}{"gfx12": {"nodeId": 1}, "cdna": {"nodeId": 2}},
	}
	for slot, want := range map[int]int{0: 0, 1: 0, 2: 1, 11: 1, 12: -1} {
		if got := p.gpuIndexOfSlot(slot); got != want {
			t.Errorf("gpuIndexOfSlot(%d) = %d, want %d", slot, got, want)
		}
	}
}

// stubCapacity serves a fixed MI355X capacity for fixture cards that have no
// DRM node on the test host.
func stubCapacity(t *testing.T) {
	old := getDeviceCapacity
	getDeviceCapacity = func(string) (amdgpu.DeviceCapacity, error) {
		return amdgpu.DeviceCapacity{VRAMMiB: 287984, CUCount: 304}, nil
	}
	t.Cleanup(func() { getDeviceCapacity = old })
}
