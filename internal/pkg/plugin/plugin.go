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

// Kubernetes (k8s) device plugin to enable registration of AMD GPU to a container cluster
package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/device"
	hamiAMD "github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/allocator"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdgpu"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdsmi"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/cuallocation"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/dmem"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/exporter"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/libcheck"
	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/utils"
	"github.com/golang/glog"
	"github.com/kubevirt/device-plugin-manager/pkg/dpm"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	"sigs.k8s.io/yaml"
)

// splitCount is how many workloads may share one GPU. Set once at startup
// from AMDGPULister.SplitCount; 0 picks it per GPU, see splitCountFor.
var splitCount = 0

// reportNodeCapacity makes RegisterInAnnotation also publish the healthy GPUs'
// memory and compute units as node capacity. Set once at startup from
// AMDGPULister.ReportNodeCapacity.
var reportNodeCapacity = false

var errDeviceCount = errors.New("device count mismatch")

// hamiAMDConfig holds the resource names the HAMi scheduler uses by default.
// ComputeSharing keeps the core request at 0 unless the container or the
// scheduler's defaultCores sets one, so 0 means there is no core limit.
var hamiAMDConfig = hamiAMD.AMDConfig{
	ResourceCountName:            "amd.com/gpu",
	ResourceMemoryName:           "amd.com/gpumem",
	ResourceMemoryPercentageName: "amd.com/gpumem-percentage",
	ResourceCoreName:             "amd.com/gpucores",
	ComputeSharing:               true,
}

// InitAMDGPUDevice writes HAMi's global InRequestDevices and SupportDevices maps
// on its first call only, which must not happen concurrently with reads.
var _ = hamiAMD.InitAMDGPUDevice(hamiAMDConfig)

const (
	gpuMemResource   = "amd.com/gpumem"
	gpuCoresResource = "amd.com/gpucores"
)

// healthyCapacity sums the memory (MiB) and compute of the healthy GPUs. Pods
// request gpucores in percent of a GPU, so each GPU counts 100.
func healthyCapacity(devices []*utils.DeviceInfo) corev1.ResourceList {
	var mem, cores int64
	for _, d := range devices {
		if d.Health {
			mem += int64(d.Devmem)
			cores += 100
		}
	}
	return corev1.ResourceList{
		gpuMemResource:   *resource.NewQuantity(mem, resource.DecimalSI),
		gpuCoresResource: *resource.NewQuantity(cores, resource.DecimalSI),
	}
}

// memoryScaling multiplies the VRAM each GPU registers with HAMi. Above 1 the
// node advertises more memory than the card has and pods that load libamvgpu
// get HIP_OVERSUBSCRIBE=true, so hipMalloc is served from managed memory that
// can spill to host RAM. Set once at startup from AMDGPULister.DeviceMemoryScaling.
var memoryScaling = 1.0

// scaledMemory returns the VRAM in MiB a GPU registers after memoryScaling.
func scaledMemory(mib int32) int32 {
	if memoryScaling == 1 {
		return mib
	}
	return int32(float64(mib) * memoryScaling)
}

// splitCountFor returns how many workloads may share the GPU at a KFD or DXG node.
// gfx12 has only 2 CP pipes for user compute queues, so more than about 2
// processes per GPU collapse each other's throughput (see README); other
// GPUs keep the long-standing default of 10.
func splitCountFor(topoNodesDir string, gpu map[string]interface{}) int {
	if splitCount > 0 {
		return splitCount
	}
	if gfxVersion(topoNodesDir, gpu) >= 120000 {
		return 2
	}
	return 10
}

// IsPartitionMode reports whether mode is a compute partition type, the
// "#<mode>" suffix hard partition devices carry in partition mode.
func IsPartitionMode(mode string) bool {
	switch mode {
	case "spx", "dpx", "tpx", "qpx", "cpx":
		return true
	}
	return false
}

func stripPartitionModeSuffix(id string) string {
	if idx := strings.LastIndex(id, "#"); idx > 0 && IsPartitionMode(id[idx+1:]) {
		return id[:idx]
	}
	return id
}

// AMDGPUPlugin implements the kubelet device plugin API for AMD GPUs.
type AMDGPUPlugin struct {
	pluginapi.UnimplementedDevicePluginServer
	// mu guards AMDGPUs, the UUID maps, deviceCache and cdiSpecDir. Device
	// discovery replaces the maps wholesale every 30s while Allocate,
	// ListAndWatch and the dmem goroutines read them; published maps are
	// never mutated, so readers may keep a reference after unlocking.
	mu          sync.RWMutex
	AMDGPUs     map[string]map[string]interface{}
	Heartbeat   chan bool
	signal      chan os.Signal
	deviceCache []*utils.DeviceInfo
	// gpuStates is what the last registration saw of each GPU, for the node Events.
	gpuStates    map[string]gpuState
	Resource     string
	devAllocator allocator.Policy
	// sysfsRoot overrides the /sys mount root used by device discovery; tests
	// point it at testdata, empty means /sys.
	sysfsRoot string
	// The AMD SMI lookups are injectable for tests; nil means the cgo
	// implementation.
	amdsmiUUIDLookup, amdsmiProductNameLookup, amdsmiMemoryPartitionLookup func([]string) (map[string]string, error)
	amdsmiPartitionProfileLookup                                           func([]string) (map[string][]amdsmi.PartitionProfile, error)
	// operatingMode is "cu" (soft whole-GPU + CU slices, default) or
	// "partition" (hard compute partitions only), resolved in Start().
	operatingMode string
	// computePartition is the partition type (spx/dpx/qpx/cpx) every GPU is
	// flipped to at startup in partition mode; empty leaves it untouched.
	computePartition string
	// cdiSpecDir, when set, makes Allocate hand out CDI devices described
	// by a spec written there instead of raw device nodes.
	cdiSpecDir string
	// schedulerDeviceConfig is the namespace/name of the HAMi scheduler's
	// device ConfigMap. Its amd defaults bound a container that names no
	// memory or cores; empty disables the lookup.
	schedulerDeviceConfig string
	allocatorInitError    bool
	// amdSMIUUIDToTopology maps the stable AMD SMI device UUID published in
	// DeviceInfo.ID back to the local topology key required during Allocate.
	amdSMIUUIDToTopology map[string]string
	// amdSMIUUIDToROCrUUID maps the scheduler-facing AMD SMI UUID to the UUID
	// spelling understood by ROCR_VISIBLE_DEVICES.
	amdSMIUUIDToROCrUUID map[string]string
	// rocrUUIDToTopology maps the ROCr UUID XCP partitions publish as
	// DeviceInfo.ID back to their topology key.
	rocrUUIDToTopology map[string]string
	// sortedBDFs lists the registered topology keys in registration order,
	// for "AMDGPU-<n>" ids that address a GPU slot by index.
	sortedBDFs []string
	// bdfToROCrUUID maps the topology BDF to its ROCr UUID for kubelet split
	// ids ("<bdf>#<slot>") resolved during Allocate.
	bdfToROCrUUID map[string]string
	// lastCapacity is the last libdrm capacity read per BDF. A GPU's CU and
	// VRAM count do not change, so a failed read reuses it instead of
	// dropping the GPU until the next discovery.
	capacityMu   sync.Mutex
	lastCapacity map[string]amdgpu.DeviceCapacity
	// capacityFailures counts the failed reads per BDF since the last good one.
	capacityFailures map[string]int
	// dmemEnabled additionally caps sliced allocations through the kernel
	// dmem cgroup controller when available, a hard driver-level VRAM cap
	// that needs no LD_AUDIT injection (see Project-HAMi/amd-hami-core#6).
	// A failure to set it is logged and never fails Allocate; libamvgpu's
	// HIP_DEVICE_MEMORY_LIMIT_<i> remains the enforcement path either way.
	dmemEnabled bool
	// hipLogLevel is LIBHIP_LOG_LEVEL for the pods that load libamvgpu (1 error to 4 debug); 0 leaves its default.
	hipLogLevel int
	// dmemCgroupRoot overrides dmem.DefaultCgroupRoot; tests point it at a
	// fake hierarchy.
	dmemCgroupRoot string
	// libcheckInspector, when non-nil, makes Allocate refuse a sliced
	// allocation whose container image is not LD_AUDIT-compatible (musl,
	// static, or glibc older than 2.34), instead of silently running it
	// unprotected (Project-HAMi/amd-hami-core#3). The check itself runs
	// before Allocate returns. When the image is refused by it but dmem is
	// available, the allocation is still admitted and the dmem cap is
	// applied asynchronously shortly after the container starts.
	libcheckInspector *libcheck.Inspector
}

type AMDGPUPluginOption func(*AMDGPUPlugin)

func NewAMDGPUPlugin(options ...AMDGPUPluginOption) *AMDGPUPlugin {
	amdGpuPlugin := &AMDGPUPlugin{operatingMode: "cu"}
	if mode := os.Getenv("OPERATING_MODE"); mode != "" {
		amdGpuPlugin.operatingMode = mode
	}
	if partition := os.Getenv("COMPUTE_PARTITION"); partition != "" {
		amdGpuPlugin.computePartition = partition
	}
	for _, option := range options {
		option(amdGpuPlugin)
	}
	return amdGpuPlugin
}

// WithCDISpecDir enables CDI device injection with specs written to dir.
func WithCDISpecDir(dir string) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.cdiSpecDir = dir
	}
}

func WithAllocator(a allocator.Policy) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.devAllocator = a
	}
}

// WithSchedulerDeviceConfig sets the namespace/name of the HAMi scheduler
// device ConfigMap read for its amd defaults during allocation validation.
func WithSchedulerDeviceConfig(ref string) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.schedulerDeviceConfig = ref
	}
}

func WithHeartbeat(ch chan bool) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.Heartbeat = ch
	}
}
func WithResource(res string) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.Resource = res
	}
}

// WithSysfsRoot points device discovery at a captured sysfs tree.
func WithSysfsRoot(root string) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.sysfsRoot = root
	}
}

// WithAmdSMI replaces the AMD SMI UUID, product-name and memory-partition lookups.
func WithAmdSMI(uuidLookup, productNameLookup, memoryPartitionLookup func([]string) (map[string]string, error)) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.amdsmiUUIDLookup = uuidLookup
		p.amdsmiProductNameLookup = productNameLookup
		p.amdsmiMemoryPartitionLookup = memoryPartitionLookup
	}
}

// WithAMDSPartitionProfiles replaces the AMD SMI partition-profile lookup.
func WithAMDSPartitionProfiles(lookup func([]string) (map[string][]amdsmi.PartitionProfile, error)) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.amdsmiPartitionProfileLookup = lookup
	}
}

// dmemUsable checks once, at startup, whether this node supports the dmem
// cap, so an unsupported node does not retry the pod cgroup for every slice.
func dmemUsable() bool {
	if dmem.Usable(dmem.DefaultCgroupRoot) {
		return true
	}
	glog.Infof("dmem: controller or systemd kubepods.slice not found under %s; sliced VRAM is capped by libamvgpu only", dmem.DefaultCgroupRoot)
	return false
}

// WithDmemBackend enables the dmem cgroup VRAM cap for sliced allocations.
func WithDmemBackend(enabled bool) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.dmemEnabled = enabled
	}
}

// WithHipLogLevel sets LIBHIP_LOG_LEVEL in the pods that load libamvgpu.
func WithHipLogLevel(level int) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		p.hipLogLevel = level
	}
}

// WithMuslFailClosed enables refusing sliced allocations on an
// LD_AUDIT-incompatible image. ctrPath and containerdSocket must resolve
// inside the plugin's own container (see internal/pkg/libcheck).
func WithMuslFailClosed(enabled bool, ctrPath, containerdSocket string) AMDGPUPluginOption {
	return func(p *AMDGPUPlugin) {
		if !enabled {
			return
		}
		p.libcheckInspector = &libcheck.Inspector{
			CtrPath:          ctrPath,
			ContainerdSocket: containerdSocket,
			Namespace:        "k8s.io",
		}
	}
}

// Start is an optional interface that could be implemented by plugin.
// If case Start is implemented, it will be executed by Manager after
// plugin instantiation and before its registration to kubelet. This
// method could be used to prepare resources before they are offered
// to Kubernetes.
func (p *AMDGPUPlugin) Start() error {
	if utils.GetClient() == nil {
		utils.InitGlobalClient()
	}
	p.signal = make(chan os.Signal, 1)
	signal.Notify(p.signal, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)

	// The node annotation overrides the env, like NVIDIA's per-node
	// nvidia.com/mig.config. Read once; changing it needs a plugin restart.
	if node, err := utils.GetNode(os.Getenv(utils.NodeNameEnvName)); err == nil {
		if mode, ok := node.Annotations[operatingModeAnnotation]; ok && mode != "" {
			p.operatingMode = mode
		}
		if partition, ok := node.Annotations[computePartitionAnnotation]; ok && partition != "" {
			p.computePartition = partition
		}
	} else {
		glog.Warningf("operating-mode: cannot read node annotations, keeping %q: %v", p.operatingMode, err)
	}
	if p.operatingMode != "cu" && p.operatingMode != "partition" {
		glog.Warningf("unknown operating mode %q, using cu", p.operatingMode)
		p.operatingMode = "cu"
	}
	glog.Infof("operating mode: %s, compute partition: %s", p.operatingMode, p.computePartition)

	// Flip GPUs not yet in the target compute partition before registration
	// reads the hardware mode. Busy GPUs fail and keep their current mode.
	if p.operatingMode == "partition" && p.computePartition != "" {
		var bdfs []string
		for _, deviceData := range amdgpu.GetPluginGPUs(p.sysRoot()) {
			bdf, _ := deviceData["devID"].(string)
			current, _ := deviceData["computePartitionType"].(string)
			if fixed, _ := deviceData["computePartitionFixed"].(bool); fixed {
				glog.Infof("GPU %s cannot change its compute partition (no available_compute_partition), keeping %s", bdf, current)
				continue
			}
			if bdf != "" && !strings.EqualFold(current, p.computePartition) {
				bdfs = append(bdfs, bdf)
			}
		}
		if err := amdsmi.SetGPUComputePartitions(bdfs, p.computePartition); err != nil {
			glog.Warningf("compute-partition flip to %s incomplete: %v", p.computePartition, err)
		}
	}

	err := p.devAllocator.Init(p.getDevices(), "")
	if err != nil {
		glog.Errorf("allocator init failed. Falling back to kubelet default allocation. Error %v", err)
		p.allocatorInitError = true
	}

	// Initialize deviceCache before Allocate rebuilds CU occupancy from Pod
	// annotations. The refresh loop starts only once this succeeds: the
	// manager retries a failed Start, and each retry would leave a loop behind.
	if err := p.RegisterInAnnotation(); err != nil {
		return fmt.Errorf("initialize device cache: %w", err)
	}
	go p.WatchAndRegister()

	return nil
}

const (
	registerAnnosKey = "hami.io/node-amd-register"
	NodeLockName     = "hami.io/mutex.lock"
	// operatingModeAnnotation and computePartitionAnnotation override the
	// OPERATING_MODE and COMPUTE_PARTITION env per node.
	operatingModeAnnotation    = "hami.io/amd-operating-mode"
	computePartitionAnnotation = "hami.io/amd-compute-partition"
)

func (p *AMDGPUPlugin) RegisterInAnnotation() error {
	devices := p.getAPIDevices()
	glog.Infof("start working on the devices: %v", devices)

	annos := make(map[string]string)
	nodeName := os.Getenv(utils.NodeNameEnvName)
	node, err := utils.GetNode(nodeName)
	if err != nil {
		glog.Errorf("get node error: %v", err)
		return err
	}

	if reportNodeCapacity {
		if err := utils.PatchNodeStatusCapacity(node, healthyCapacity(devices)); err != nil {
			glog.Errorf("patch node capacity error: %v", err)
		}
	} else if err := utils.ClearNodeStatusCapacity(node, gpuMemResource, gpuCoresResource); err != nil {
		// A run with reporting on left these behind; kubelet would keep
		// rejecting Pods that ask for more than the stale value.
		glog.Errorf("clear stale node capacity error: %v", err)
	}

	warnModeChangeInUse(node, devices)
	annos[registerAnnosKey] = marshalNodeDevices(devices)
	glog.Infof("patch node with the following annos %v", annos)
	err = utils.PatchNodeAnnotations(node, annos)
	if err != nil {
		glog.Errorf("patch node error: %v", err)
		return err
	}
	p.reportHealthChanges(node, devices)
	return nil
}

// sysRoot is the sysfs mount root device discovery reads.
func (p *AMDGPUPlugin) sysRoot() string {
	if p.sysfsRoot == "" {
		return "/sys"
	}
	return p.sysfsRoot
}

// kfdNodesDir is the KFD topology nodes directory under the sysfs root.
func (p *AMDGPUPlugin) kfdNodesDir() string {
	return filepath.Join(p.sysRoot(), "class/kfd/kfd/topology/nodes")
}

// xcpParents is the set of BDFs with XCP partitions in the device map.
func xcpParents(devices map[string]map[string]interface{}) map[string]bool {
	parents := make(map[string]bool)
	for key, deviceData := range devices {
		if bdf, _ := deviceData["devID"].(string); strings.HasPrefix(key, "amdgpu_xcp_") && bdf != "" {
			parents[bdf] = true
		}
	}
	return parents
}

// isSchedulableTopologyKey: in cu mode every whole-GPU key registers (CU
// slicing over the full GPU); XCP partition keys only register in partition
// mode, where they replace their parent GPU. A partitioned GPU whose kernel
// exposes no XCP nodes registers whole.
func (p *AMDGPUPlugin) isSchedulableTopologyKey(key string, deviceData map[string]interface{}, parents map[string]bool) bool {
	if strings.HasPrefix(key, "amdgpu_xcp_") {
		return p.operatingMode == "partition"
	}
	if p.operatingMode == "partition" {
		bdf, _ := deviceData["devID"].(string)
		return !parents[bdf]
	}
	return true
}

// hardPartitionType is the compute partition type a GPU registers as a hard
// device in partition mode, "" when it stays CU-sliced: partition mode is
// off, the GPU reports no type, or its partition cannot be changed (SR-IOV VF).
func (p *AMDGPUPlugin) hardPartitionType(deviceData map[string]interface{}) string {
	if p.operatingMode != "partition" {
		return ""
	}
	if fixed, _ := deviceData["computePartitionFixed"].(bool); fixed {
		return ""
	}
	t, _ := deviceData["computePartitionType"].(string)
	return t
}

// partitionCapableBDFs lists the whole-GPU BDFs that report a compute
// partition type in sysfs.
func partitionCapableBDFs(devices map[string]map[string]interface{}) []string {
	var bdfs []string
	for key, deviceData := range devices {
		bdf, _ := deviceData["devID"].(string)
		computeType, _ := deviceData["computePartitionType"].(string)
		if fixed, _ := deviceData["computePartitionFixed"].(bool); !strings.HasPrefix(key, "amdgpu_xcp_") && bdf != "" && computeType != "" && !fixed {
			bdfs = append(bdfs, bdf)
		}
	}
	return bdfs
}

// numPartitionsForMode is the partition count of computeType, 1 if unknown.
func numPartitionsForMode(profiles []amdsmi.PartitionProfile, computeType string) int {
	for _, profile := range profiles {
		if strings.EqualFold(profile.Type, computeType) {
			return profile.NumPartitions
		}
	}
	return 1
}

// partitionCounts maps each whole-GPU BDF to the partition count of its
// current compute type, the capacity divisor for its XCP entries.
func partitionCounts(devices map[string]map[string]interface{}, profiles map[string][]amdsmi.PartitionProfile) map[string]int {
	counts := make(map[string]int, len(devices))
	for key, deviceData := range devices {
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			continue
		}
		bdf, _ := deviceData["devID"].(string)
		computeType, _ := deviceData["computePartitionType"].(string)
		if gpuProfiles, ok := profiles[strings.ToLower(bdf)]; ok && bdf != "" {
			counts[bdf] = numPartitionsForMode(gpuProfiles, computeType)
		}
	}
	return counts
}

// kubeletIDs lists the kubelet device ids of one topology entry: a single
// hard "<key>#<type>" in partition mode, splitCountFor soft slots otherwise.
// It must stay in step with registerHardEntry.
func (p *AMDGPUPlugin) kubeletIDs(key string, deviceData map[string]interface{}) []string {
	if t := p.hardPartitionType(deviceData); t != "" {
		return []string{key + "#" + t}
	}
	ids := make([]string, splitCountFor(p.kfdNodesDir(), deviceData))
	for i := range ids {
		ids[i] = fmt.Sprintf("%s#%d", key, i)
	}
	return ids
}

// registerHardEntry turns a device into its whole-partition form in
// partition mode; GPUs without a compute partition type stay soft. The ID
// stays the same as in cu mode: Pods allocated before an operating-mode
// switch reference it, and the scheduler and CU rebuild must still find them.
func (p *AMDGPUPlugin) registerHardEntry(deviceData map[string]interface{}, info *utils.DeviceInfo) bool {
	computePartitionType := p.hardPartitionType(deviceData)
	if computePartitionType == "" {
		return false
	}
	info.Mode = computePartitionType
	info.Count = 1
	return true
}

func (p *AMDGPUPlugin) getAPIDevices() []*utils.DeviceInfo {
	uuidLookup, nameLookup, memoryPartitionLookup := p.amdsmiUUIDLookup, p.amdsmiProductNameLookup, p.amdsmiMemoryPartitionLookup
	if uuidLookup == nil {
		uuidLookup = amdsmi.GetAMDSMIUUIDs
	}
	if nameLookup == nil {
		nameLookup = amdsmi.GetAMDSMIProductNames
	}
	if memoryPartitionLookup == nil {
		memoryPartitionLookup = amdsmi.GetAMDSCurrentMemoryPartitions
	}
	partitionProfileLookup := p.amdsmiPartitionProfileLookup
	if partitionProfileLookup == nil {
		partitionProfileLookup = amdsmi.GetAMDGPUPartitionProfiles
	}
	gpus := amdgpu.GetPluginGPUs(p.sysRoot())

	// Whole-GPU capacity is read once per GPU through libdrm. XCP partitions
	// share their parent's PCI BDF and get an even share of that capacity.
	capacityByBDF := make(map[string]amdgpu.DeviceCapacity)
	for key, deviceData := range gpus {
		bdf, _ := deviceData["devID"].(string)
		if strings.HasPrefix(key, "amdgpu_xcp_") || bdf == "" {
			continue
		}
		if info, ok := deviceData["dxg"].(amdgpu.DXGInfo); ok {
			capacityByBDF[bdf] = info.DeviceCapacity
			continue
		}
		card, _ := deviceData["card"].(int)
		capacity, err := p.deviceCapacity(bdf, card)
		if err != nil {
			// With no CU or VRAM count every slice of it would fail in
			// Allocate, and rebuilding CU occupancy would fail the node.
			glog.Errorf("skip GPU %s: libdrm capacity lookup failed (card%d): %v", key, card, err)
			continue
		}
		capacityByBDF[bdf] = capacity
	}

	// Resolve a stable per-device UUID through the AMD SMI C API. Unlike the
	// node labeller, this is not an aggregated node-level value and supports
	// SR-IOV virtual functions.
	bdfs := make([]string, 0, len(gpus))
	for _, deviceData := range gpus {
		if bdf, ok := deviceData["devID"].(string); ok && deviceData["dxg"] == nil {
			bdfs = append(bdfs, bdf)
		}
	}
	amdSMIUUIDs, err := uuidLookup(bdfs)
	if err != nil {
		glog.Warningf("AMD SMI UUID lookup incomplete; GPUs without an AMD SMI UUID will not be registered: %v", err)
	}
	toTopology := make(map[string]string, len(gpus))
	toROCr := make(map[string]string, len(gpus))
	bdfToROCr := make(map[string]string, len(gpus))
	rocrToTopology := make(map[string]string, len(gpus))
	rocrUUIDs := amdgpu.GetROCrUUIDsFromTopology(filepath.Join(p.sysRoot(), "class/kfd/kfd"))
	amdSMIProductNames, err := nameLookup(bdfs)
	if err != nil {
		glog.Warningf("AMD SMI product-name lookup incomplete; using amd-gpu where necessary: %v", err)
	}
	// WSL has no AMD SMI device. Reuse the ROCDXG snapshot from discovery.
	if info, ok := gpus[amdgpu.DXGBDF]["dxg"].(amdgpu.DXGInfo); ok {
		amdSMIUUIDs[amdgpu.DXGBDF] = amdgpu.DXGUUID
		amdSMIProductNames[amdgpu.DXGBDF] = info.ProductName
	}
	var memoryPartitions map[string]string
	var partitionProfiles map[string][]amdsmi.PartitionProfile
	if partitionBDFs := partitionCapableBDFs(gpus); len(partitionBDFs) > 0 {
		if memoryPartitions, err = memoryPartitionLookup(partitionBDFs); err != nil {
			glog.Warningf("AMD SMI memory-partition lookup incomplete; keeping sysfs values: %v", err)
		}
		if partitionProfiles, err = partitionProfileLookup(partitionBDFs); err != nil {
			glog.Warningf("AMD SMI partition-profile lookup incomplete: %v", err)
		}
	}
	partitionsByBDF := partitionCounts(gpus, partitionProfiles)
	parents := xcpParents(gpus)
	pciBDFByDevID := make(map[string]string, len(gpus))
	for key, deviceData := range gpus {
		if devID, _ := deviceData["devID"].(string); !strings.HasPrefix(key, "amdgpu_xcp_") && devID != "" {
			pciBDFByDevID[devID] = strings.ToLower(key)
		}
	}

	// GPUs the exporter reports unhealthy (ECC, throttling) stay listed but
	// marked, so the scheduler stops placing pods on a GPU kubelet would refuse.
	unhealthy := exporter.UnhealthyGPUs()

	keys := make([]string, 0, len(gpus))
	for key := range gpus {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	out := make([]*utils.DeviceInfo, 0, len(keys))
	sortedBDFs := make([]string, 0, len(keys))
	nodeIDs := make([]int, 0, len(keys))
	for _, key := range keys {
		deviceData := gpus[key]
		if !p.isSchedulableTopologyKey(key, deviceData, parents) {
			continue
		}

		card, _ := deviceData["card"].(int)
		numa, _ := deviceData["numaNode"].(int)
		bdf, ok := deviceData["devID"].(string)
		if !ok || bdf == "" {
			glog.Errorf("skip GPU %s: missing PCI BDF in topology", key)
			continue
		}
		capacity, ok := capacityByBDF[bdf]
		if !ok {
			continue
		}
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			capacity = amdgpu.PartitionCapacity(capacity, partitionsByBDF[bdf])
		}
		renderD, ok := deviceData["renderD"].(int)
		if !ok || renderD <= 0 {
			glog.Errorf("skip GPU %s: missing or invalid render node in topology", key)
			continue
		}
		rocrUUID := rocrUUIDs[renderD]
		if deviceData["dxg"] != nil {
			rocrUUID = "" // DXG always uses container-local index 0.
		} else if rocrUUID == "" {
			// APUs report KFD unique_id 0; Allocate addresses them by index.
			glog.Warningf("GPU %s has no ROCr UUID for renderD%d; using its container-local index", key, renderD)
		}

		// Whole GPUs publish the AMD SMI UUID, XCP partitions their ROCr UUID.
		infoID := rocrUUID
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			if rocrUUID == "" {
				glog.Errorf("skip partition %s: no ROCr UUID for renderD%d", key, renderD)
				continue
			}
			rocrToTopology[rocrUUID] = key
		} else {
			uuid, found := amdSMIUUIDs[strings.ToLower(bdf)]
			if !found || uuid == "" {
				// Do not fall back to a node/BDF-derived ID. The scheduler must only
				// see stable, hardware-bound AMD SMI UUIDs.
				glog.Errorf("skip GPU %s: AMD SMI did not return a UUID for topology BDF %s", key, bdf)
				continue
			}
			toTopology[uuid] = key
			toROCr[uuid] = rocrUUID
			infoID = uuid
			// AMD SMI reports the current memory partition for whole GPUs;
			// prefer it over the sysfs read.
			if partition, ok := memoryPartitions[strings.ToLower(bdf)]; ok && partition != "" {
				deviceData["memoryPartitionType"] = partition
			}
		}
		bdfToROCr[key] = rocrUUID

		nodeId, _ := deviceData["nodeId"].(int)
		customInfo := deviceCustomInfo(key, p.kfdNodesDir(), deviceData)
		customInfo["pciBDF"] = pciBDFByDevID[bdf]
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			memoryPartitionType, _ := deviceData["memoryPartitionType"].(string)
			computePartitionType, _ := deviceData["computePartitionType"].(string)
			customInfo["partitionProfile"] = computePartitionType + "_" + memoryPartitionType
		} else if profiles, ok := partitionProfiles[strings.ToLower(bdf)]; ok {
			customInfo["partitionProfiles"] = profiles
		}
		productName := amdSMIProductNames[strings.ToLower(bdf)]
		if id, err := amdgpu.ParseTopologyProperties(filepath.Join(p.kfdNodesDir(), strconv.Itoa(nodeId), "properties"), deviceIDRe); err == nil {
			productName = amdgpu.InstinctProductName(id, productName)
		}
		deviceType := "amd-gpu"
		if productName != "" {
			deviceType = productName
		}

		info := &utils.DeviceInfo{
			ID:           infoID,
			Index:        uint(card),
			Count:        int32(splitCountFor(p.kfdNodesDir(), deviceData)),
			Devmem:       scaledMemory(capacity.VRAMMiB),
			Devcore:      capacity.CUCount,
			Type:         deviceType,
			Numa:         numa,
			Mode:         "",
			Health:       !unhealthy[key] && !unhealthy[pciBDFByDevID[bdf]] && p.capacityReadable(bdf),
			DeviceVendor: "amd",
			CustomInfo:   customInfo,
		}
		if p.registerHardEntry(deviceData, info) {
			glog.Infof("registered hard partition device %s (mode %s)", info.ID, info.Mode)
		}
		sortedBDFs = append(sortedBDFs, key)
		nodeIDs = append(nodeIDs, nodeId)
		out = append(out, info)
	}

	addXGMIPeers(out, nodeIDs, p.kfdNodesDir())

	p.publish(gpus, toTopology, toROCr, bdfToROCr, rocrToTopology, sortedBDFs, out)
	return out
}

// publish swaps in a new discovery result for Allocate, ListAndWatch and the
// dmem goroutines to read.
func (p *AMDGPUPlugin) publish(gpus map[string]map[string]interface{}, toTopology, toROCr, bdfToROCr, rocrToTopology map[string]string, sortedBDFs []string, devices []*utils.DeviceInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.AMDGPUs, p.amdSMIUUIDToTopology, p.amdSMIUUIDToROCrUUID, p.bdfToROCrUUID, p.deviceCache = gpus, toTopology, toROCr, bdfToROCr, devices
	p.rocrUUIDToTopology, p.sortedBDFs = rocrToTopology, sortedBDFs
}

// getDeviceCapacity is amdgpu.GetDeviceCapacity, replaceable in tests.
var getDeviceCapacity = amdgpu.GetDeviceCapacity

// deviceCapacity reads the capacity of the GPU at bdf through libdrm. Opening
// the card can fail for a moment (seen as EACCES on an RX 9060 XT every few
// minutes); the last value read for the GPU is used then, so the GPU stays
// registered. A GPU never read is still an error.
func (p *AMDGPUPlugin) deviceCapacity(bdf string, card int) (amdgpu.DeviceCapacity, error) {
	capacity, err := getDeviceCapacity(fmt.Sprintf("card%d", card))
	p.capacityMu.Lock()
	defer p.capacityMu.Unlock()
	if err != nil {
		last, ok := p.lastCapacity[bdf]
		if !ok {
			return amdgpu.DeviceCapacity{}, err
		}
		if p.capacityFailures == nil {
			p.capacityFailures = map[string]int{}
		}
		p.capacityFailures[bdf]++
		glog.Warningf("GPU %s: libdrm capacity lookup failed (card%d), using the last value: %v", bdf, card, err)
		return last, nil
	}
	if p.lastCapacity == nil {
		p.lastCapacity = map[string]amdgpu.DeviceCapacity{}
	}
	p.lastCapacity[bdf] = capacity
	delete(p.capacityFailures, bdf)
	return capacity, nil
}

// maxCapacityFailures is how many failed reads in a row, one per 30s
// discovery, still count as the short EACCES that deviceCapacity bridges.
const maxCapacityFailures = 3

// capacityReadable reports whether the GPU at bdf could be read lately.
func (p *AMDGPUPlugin) capacityReadable(bdf string) bool {
	p.capacityMu.Lock()
	defer p.capacityMu.Unlock()
	return p.capacityFailures[bdf] < maxCapacityFailures
}

func marshalNodeDevices(devices []*utils.DeviceInfo) string {
	b, err := json.Marshal(devices)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// WatchAndRegister keeps the node annotation the scheduler reads up to
// date, every 30s, or 5s after a failure.
func (p *AMDGPUPlugin) WatchAndRegister() {
	wait := 30 * time.Second
	for {
		time.Sleep(wait)
		wait = 30 * time.Second
		if err := p.RegisterInAnnotation(); err != nil {
			glog.Errorf("Failed to register annotation, retrying in 5s: %v", err)
			wait = 5 * time.Second
		}
	}
}

func (p *AMDGPUPlugin) getDevices() []*allocator.Device {
	devices := amdgpu.GetPluginGPUs(p.sysRoot())
	parents := xcpParents(devices)
	var deviceList []*allocator.Device
	for id, deviceData := range devices {
		if !p.isSchedulableTopologyKey(id, deviceData, parents) {
			continue
		}
		for _, kid := range p.kubeletIDs(id, deviceData) {
			deviceList = append(deviceList, &allocator.Device{
				Id:                   kid,
				Card:                 deviceData["card"].(int),
				RenderD:              deviceData["renderD"].(int),
				DevId:                deviceData["devID"].(string),
				ComputePartitionType: deviceData["computePartitionType"].(string),
				MemoryPartitionType:  deviceData["memoryPartitionType"].(string),
				NodeId:               deviceData["nodeId"].(int),
				NumaNode:             deviceData["numaNode"].(int),
			})
		}
	}
	return deviceList
}

func (p *AMDGPUPlugin) Stop() error {
	return nil
}

// GetDevicePluginOptions returns options to be communicated with Device
// Manager
func (p *AMDGPUPlugin) GetDevicePluginOptions(ctx context.Context, e *pluginapi.Empty) (*pluginapi.DevicePluginOptions, error) {
	if p.allocatorInitError {
		return &pluginapi.DevicePluginOptions{}, nil
	}
	return &pluginapi.DevicePluginOptions{
		GetPreferredAllocationAvailable: true,
	}, nil
}

// PreStartContainer is expected to be called before each container start if indicated by plugin during registration phase.
// PreStartContainer allows kubelet to pass reinitialized devices to containers.
// PreStartContainer allows Device Plugin to run device specific operations on the Devices requested
func (p *AMDGPUPlugin) PreStartContainer(ctx context.Context, r *pluginapi.PreStartContainerRequest) (*pluginapi.PreStartContainerResponse, error) {
	return &pluginapi.PreStartContainerResponse{}, nil
}

// ListAndWatch returns a stream of List of Devices
// Whenever a Device state change or a Device disappears, ListAndWatch
// returns the new list
func (p *AMDGPUPlugin) ListAndWatch(e *pluginapi.Empty, s pluginapi.DevicePlugin_ListAndWatchServer) error {
	gpus := amdgpu.GetPluginGPUs(p.sysRoot())
	glog.Infof("Found %d AMDGPUs", len(gpus))
	p.mu.Lock()
	p.AMDGPUs = gpus
	if p.cdiSpecDir != "" {
		if err := writeCDISpec(p.cdiSpecDir, gpus); err != nil {
			glog.Errorf("write CDI spec to %s: %v; falling back to device nodes", p.cdiSpecDir, err)
			p.cdiSpecDir = ""
		}
	}
	p.mu.Unlock()
	return p.serveDevices(s, p.kubeletDevices(gpus, amdgpu.IsHomogeneous(gpus), p.Resource), amdgpu.DevFunctional)
}

// kubeletDevices lists the devices kubelet sees for resource: every
// schedulable entry on a homogeneous node, otherwise the entries whose
// partition type is resource. In cu mode each GPU is split into slots, in
// partition mode each hard partition is one "<key>#<type>" device.
func (p *AMDGPUPlugin) kubeletDevices(gpus map[string]map[string]interface{}, homogeneous bool, resource string) []*pluginapi.Device {
	parents := xcpParents(gpus)
	byType := make(map[string][]*pluginapi.Device)
	for id, device := range gpus {
		if !p.isSchedulableTopologyKey(id, device, parents) {
			continue
		}
		numa := int64(device["numaNode"].(int))
		glog.Infof("Watching GPU with bus ID: %s NUMA Node: %d", id, numa)
		var topology *pluginapi.TopologyInfo
		if numa >= 0 { // sysfs reports -1 when the GPU has no affinity
			topology = &pluginapi.TopologyInfo{Nodes: []*pluginapi.NUMANode{{ID: numa}}}
		}
		partitionType := device["computePartitionType"].(string) + "_" + device["memoryPartitionType"].(string)
		if fixed, _ := device["computePartitionFixed"].(bool); fixed {
			partitionType = "" // same grouping as UniquePartitionConfigCount: not a partitioned GPU
		}
		for _, kid := range p.kubeletIDs(id, device) {
			byType[partitionType] = append(byType[partitionType], &pluginapi.Device{ID: kid, Health: pluginapi.Healthy, Topology: topology})
		}
	}
	if homogeneous {
		resource = ""
	}
	return devicesForResource(byType, resource)
}

// devicesForResource returns the devices of one partition type, or every
// device when none matches: a mixed node under the single strategy
// registers everything as "gpu".
func devicesForResource(byType map[string][]*pluginapi.Device, resource string) []*pluginapi.Device {
	if devs, ok := byType[resource]; ok {
		return devs
	}
	var all []*pluginapi.Device
	for _, devs := range byType {
		all = append(all, devs...)
	}
	return all
}

// serveDevices sends devs, then resends them with fresh health on every
// heartbeat until kubelet closes the stream or the plugin is told to stop.
// A stream left running after kubelet restarts would keep taking heartbeats
// from the live one.
func (p *AMDGPUPlugin) serveDevices(s pluginapi.DevicePlugin_ListAndWatchServer, devs []*pluginapi.Device, functional func(card string) bool) error {
	if err := s.Send(&pluginapi.ListAndWatchResponse{Devices: devs}); err != nil {
		return err
	}
	for {
		select {
		case <-p.Heartbeat:
			// exporter state (ECC, throttle) where available, then a GPU whose
			// DRM device cannot be opened is unhealthy regardless
			exporter.PopulatePerGPUDHealth(devs, pluginapi.Healthy)
			p.markNonFunctional(devs, functional)
			if err := s.Send(&pluginapi.ListAndWatchResponse{Devices: devs}); err != nil {
				return err
			}
		case <-s.Context().Done():
			return nil
		case <-p.signal:
			glog.Infof("Received signal, exiting")
			return nil
		}
	}
}

// markNonFunctional marks every split of a GPU unhealthy when functional
// reports that its DRM card cannot be opened, or the GPU is no longer known.
func (p *AMDGPUPlugin) markNonFunctional(devs []*pluginapi.Device, functional func(card string) bool) {
	p.mu.RLock()
	gpus := p.AMDGPUs
	p.mu.RUnlock()
	ok := map[string]bool{}
	for _, d := range devs {
		id := strings.SplitN(d.ID, "#", 2)[0]
		f, seen := ok[id]
		if !seen {
			card, known := gpus[id]["card"].(int)
			if gpus[id]["dxg"] != nil {
				f = amdgpu.DXGAvailable()
			} else {
				f = known && functional(fmt.Sprintf("card%d", card))
			}
			ok[id] = f
		}
		if !f {
			d.Health = pluginapi.Unhealthy
		}
	}
}

// GetPreferredAllocation returns a preferred set of devices to allocate
// from a list of available ones. The resulting preferred allocation is not
// guaranteed to be the allocation ultimately performed by the
// devicemanager. It is only designed to help the devicemanager make a more
// informed allocation decision when possible.
func (p *AMDGPUPlugin) GetPreferredAllocation(ctx context.Context, req *pluginapi.PreferredAllocationRequest) (*pluginapi.PreferredAllocationResponse, error) {
	response := &pluginapi.PreferredAllocationResponse{}
	for _, req := range req.ContainerRequests {
		allocatedIDs, err := p.devAllocator.Allocate(req.AvailableDeviceIDs, req.MustIncludeDeviceIDs, int(req.AllocationSize))
		if err != nil {
			// GPA is advisory and an error fails admission, so hand back
			// kubelet's own ids when the allocator cannot map them.
			glog.Warningf("preferred allocation failed (%v); echoing kubelet device ids", err)
			allocatedIDs = echoPreferred(req.AvailableDeviceIDs, req.MustIncludeDeviceIDs, int(req.AllocationSize))
		}
		resp := &pluginapi.ContainerPreferredAllocationResponse{
			DeviceIDs: allocatedIDs,
		}
		response.ContainerResponses = append(response.ContainerResponses, resp)
	}
	return response, nil
}

// echoPreferred returns size ids, must-include first, in kubelet's order.
func echoPreferred(available, must []string, size int) []string {
	out := make([]string, 0, size)
	seen := make(map[string]bool, size)
	for _, id := range append(append([]string{}, must...), available...) {
		if len(out) == size {
			break
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// parseAMDGPUIndex returns the slot index of an "AMDGPU-<n>" id, -1 otherwise.
func parseAMDGPUIndex(id string) int {
	idx := strings.LastIndex(id, "AMDGPU-")
	if idx < 0 {
		return -1
	}
	n, err := strconv.Atoi(id[idx+len("AMDGPU-"):])
	if err != nil {
		return -1
	}
	return n
}

// deviceDataFromAllocationUUID resolves the id published in DeviceInfo.ID
// (AMD SMI UUID, or ROCr UUID for XCP partitions, optionally with a
// "#<type>" hard-entry suffix) to the local topology of the device.
func (p *AMDGPUPlugin) deviceDataFromAllocationUUID(uuid string) (map[string]interface{}, error) {
	uuid = stripPartitionModeSuffix(uuid)
	p.mu.RLock()
	gpus, toTopology, rocrToTopology := p.AMDGPUs, p.amdSMIUUIDToTopology, p.rocrUUIDToTopology
	p.mu.RUnlock()
	if topoKey, ok := toTopology[uuid]; ok {
		if d, found := gpus[topoKey]; found {
			return d, nil
		}
		return nil, fmt.Errorf("AMD SMI UUID %q resolves to unavailable topology key %q", uuid, topoKey)
	}
	if topoKey, ok := rocrToTopology[uuid]; ok {
		if d, found := gpus[topoKey]; found {
			return d, nil
		}
		return nil, fmt.Errorf("ROCr UUID %q resolves to unavailable topology key %q", uuid, topoKey)
	}
	// kubelet ids are "<key>#<slot>", or "<key>#<type>" for a hard partition,
	// whose suffix is already stripped here; resolve the bare key directly.
	if d, found := gpus[strings.SplitN(uuid, "#", 2)[0]]; found {
		return d, nil
	}
	if key := p.topologyKeyOfSlot(parseAMDGPUIndex(uuid)); key != "" {
		if d, found := gpus[key]; found {
			return d, nil
		}
	}
	return nil, fmt.Errorf("no local GPU topology entry for device id %q", uuid)
}

// gpuIndexOfSlot maps a flat slot index across the registered GPUs (in
// sortedBDFs order, each with its own slot count) to the GPU's position.
func (p *AMDGPUPlugin) gpuIndexOfSlot(i int) int {
	p.mu.RLock()
	gpus, sortedBDFs := p.AMDGPUs, p.sortedBDFs
	p.mu.RUnlock()
	if i < 0 {
		return -1
	}
	for idx, bdf := range sortedBDFs {
		n := splitCountFor(p.kfdNodesDir(), gpus[bdf])
		if i < n {
			return idx
		}
		i -= n
	}
	return -1
}

// topologyKeyOfSlot is the topology key of slot i, "" if none.
func (p *AMDGPUPlugin) topologyKeyOfSlot(i int) string {
	idx := p.gpuIndexOfSlot(i)
	p.mu.RLock()
	defer p.mu.RUnlock()
	if idx < 0 || idx >= len(p.sortedBDFs) {
		return ""
	}
	return p.sortedBDFs[idx]
}

func (p *AMDGPUPlugin) rocrUUIDFromAllocationUUID(uuid string) (string, error) {
	uuid = stripPartitionModeSuffix(uuid)
	if strings.HasPrefix(uuid, "GPU-") {
		return uuid, nil
	}
	p.mu.RLock()
	toROCr, bdfToROCr := p.amdSMIUUIDToROCrUUID, p.bdfToROCrUUID
	p.mu.RUnlock()
	// An empty ROCr UUID is a known GPU without one, see rocrVisibleList.
	if rocrUUID, ok := toROCr[uuid]; ok {
		return rocrUUID, nil
	}
	if rocrUUID, ok := bdfToROCr[strings.SplitN(uuid, "#", 2)[0]]; ok {
		return rocrUUID, nil
	}
	if key := p.topologyKeyOfSlot(parseAMDGPUIndex(uuid)); key != "" {
		if rocrUUID, ok := bdfToROCr[key]; ok {
			return rocrUUID, nil
		}
	}
	return "", fmt.Errorf("no ROCr UUID for device id %q", uuid)
}

func addDXGDevices(car *pluginapi.ContainerAllocateResponse, cdi bool) {
	car.Envs["HSA_ENABLE_DXG_DETECTION"] = "1"
	hostDir := "/usr/lib" + amdgpu.DXCoreSubdir() + "/"
	for _, lib := range []string{"libdxcore.so", "libd3d12.so", "libd3d12core.so"} {
		car.Mounts = append(car.Mounts, &pluginapi.Mount{
			ContainerPath: "/usr/lib/" + lib, HostPath: hostDir + lib, ReadOnly: true,
		})
	}
	if cdi {
		car.CdiDevices = []*pluginapi.CDIDevice{{Name: cdiKind + "=dxg"}}
	} else {
		car.Devices = []*pluginapi.DeviceSpec{{HostPath: "/dev/dxg", ContainerPath: "/dev/dxg", Permissions: "rw"}}
	}
}

// Allocate is called during container creation so that the Device
// Plugin can run device specific operations and instruct Kubelet
// of the steps to make the Device available in the container
func (p *AMDGPUPlugin) Allocate(ctx context.Context, r *pluginapi.AllocateRequest) (*pluginapi.AllocateResponse, error) {
	response := &pluginapi.AllocateResponse{}

	// resolve device allocation from annotation
	glog.Infof("Allocate request: %+v", r)
	nodename := os.Getenv(utils.NodeNameEnvName)
	current, err := utils.GetPendingPod(ctx, nodename)
	trackedPod := err == nil
	if !trackedPod {
		if !errors.Is(err, utils.ErrNoPendingPod) {
			return &pluginapi.AllocateResponse{}, err
		}
		// No Pod on this node carries HAMi's bind-time annotations, most
		// often because a different scheduler or a second device plugin
		// placed this Pod directly on the kubelet-reported device ids
		// (see besteffort_policy.go's same assumption on the list side).
		// Serve the whole GPUs kubelet asked for instead of failing the
		// Pod; there is no HAMi-tracked Pod to persist CU state against
		// or to release a node lock for.
		glog.Warningf("no HAMi-tracked pod pending on node %s (%v); serving kubelet device ids %v as whole GPUs", nodename, err, r.ContainerRequests)
		current = &corev1.Pod{}
	}
	// podCuAllocList holds every CU of the pod, podSteadyList only those of
	// its app and sidecar containers. A regular init container exits before
	// the app containers start, so they may reuse its CUs.
	podCuAllocList := map[string]string{}
	podSteadyList := map[string]string{}
	for _, a := range []struct {
		key  string
		into map[string]string
	}{{utils.CuAllocation, podCuAllocList}, {utils.CuAllocationSteady, podSteadyList}} {
		if raw := strings.TrimSpace(current.Annotations[a.key]); raw != "" {
			if err := json.Unmarshal([]byte(raw), &a.into); err != nil {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, fmt.Errorf("parse existing %s: %w", a.key, err)
			}
		}
	}
	if _, ok := current.Annotations[utils.CuAllocationSteady]; !ok {
		// Written by a plugin that did not record it: reuse nothing.
		maps.Copy(podSteadyList, podCuAllocList)
	}
	// Pod annotations are the source of truth. The scheduler keeps the node
	// locked until this allocation is persisted, so a direct API read gives us
	// the complete bitmap committed by all preceding Pods without depending on
	// informer delivery. This pod's own CUs come from its steady list only.
	cuAllocationSnapshot, err := p.rebuildCUAllocations(ctx, nodename, current.UID)
	if err != nil {
		utils.PodAllocationFailed(nodename, current, NodeLockName)
		return &pluginapi.AllocateResponse{}, fmt.Errorf("rebuild CU allocation for node %s: %w", nodename, err)
	}
	if err := p.addIDLists(cuAllocationSnapshot, podSteadyList); err != nil {
		utils.PodAllocationFailed(nodename, current, NodeLockName)
		return &pluginapi.AllocateResponse{}, fmt.Errorf("add CU allocation of pod %s/%s: %w", current.Namespace, current.Name, err)
	}
	hostHookPath := os.Getenv("HOST_HOOK_PATH")
	p.mu.RLock()
	cdiSpecDir := p.cdiSpecDir
	p.mu.RUnlock()
	glog.Infof("Allocate pod name is %s/%s, annotation is %+v", current.Namespace, current.Name, current.Annotations)

	// True when any container requests a core or memory slice; the CU
	// persistence and node lock guard shared occupancy only.
	slicedCU := false
	for idx := range r.ContainerRequests {
		currentCtr, devreq, err := utils.GetNextDeviceRequest("amd", *current)
		fromScheduler := err == nil && len(devreq) == len(r.ContainerRequests[idx].DevicesIds)
		if !fromScheduler {
			// An annotation that does not match the request must not turn into
			// whole GPUs without a limit.
			if _, ok := current.Annotations[utils.DeviceToAllocate]; ok {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, fmt.Errorf("unusable %s: %d devices for %d requested: %w", utils.DeviceToAllocate, len(devreq), len(r.ContainerRequests[idx].DevicesIds), cmp.Or(err, errDeviceCount))
			}
			// No scheduler annotation: fall back to kubelet's own allocation
			// as whole GPUs.
			glog.Warningf("annotation allocation unavailable (%v); using kubelet device ids %v", err, r.ContainerRequests[idx].DevicesIds)
			devreq = utils.ContainerDevices{}
			for _, id := range r.ContainerRequests[idx].DevicesIds {
				devreq = append(devreq, utils.ContainerDevice{UUID: id, Type: "AMDGPU", Usedcores: 0})
			}
		} else {
			glog.Infof("scheduler allocation for container %s: %+v", currentCtr.Name, devreq)
			// The annotation is not authenticated; reject an allocation
			// granting more than the container's own limits before erasing it
			// (erasing patches the API server and consumes the entry).
			if err := p.validateContainerAllocation(ctx, &currentCtr, devreq); err != nil {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, err
			}
		}

		car := pluginapi.ContainerAllocateResponse{
			Envs: map[string]string{},
		}
		rocrVisibleDevices := make([]string, 0, len(devreq))
		renderMinors := make([]int, 0, len(devreq))

		// KFD + DRI from annotation UUID topology; with CDI the spec carries them.
		// DXG allocations use /dev/dxg instead.
		for i, d := range devreq {
			glog.Infof("Allocating device from annotation UUID: %s", d.UUID)
			deviceData, topoErr := p.deviceDataFromAllocationUUID(d.UUID)
			if topoErr != nil {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, topoErr
			}
			if deviceData["dxg"] != nil {
				// ROCr selects one driver per process. Only DXG index 0 is exposed.
				if len(devreq) != 1 {
					if trackedPod {
						utils.PodAllocationFailed(nodename, current, NodeLockName)
					}
					return nil, errors.New("a DXG GPU must be the only GPU in its container")
				}
				addDXGDevices(&car, cdiSpecDir != "")
				rocrVisibleDevices = append(rocrVisibleDevices, "0")
				continue
			}
			cardMinor, cok := deviceData["card"].(int)
			renderMinor, rok := deviceData["renderD"].(int)
			if !cok || !rok {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, fmt.Errorf("invalid card/renderD in topology for UUID %q", d.UUID)
			}
			rocrUUID, rocrErr := p.rocrUUIDFromAllocationUUID(d.UUID)
			if rocrErr != nil {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, rocrErr
			}
			rocrVisibleDevices = append(rocrVisibleDevices, rocrUUID)
			renderMinors = append(renderMinors, renderMinor)
			if cdiSpecDir != "" {
				car.CdiDevices = append(car.CdiDevices, &pluginapi.CDIDevice{Name: cdiDeviceName(cardMinor)})
				continue
			}
			if i == 0 {
				car.Devices = append(car.Devices, &pluginapi.DeviceSpec{
					HostPath: "/dev/kfd", ContainerPath: "/dev/kfd", Permissions: "rw",
				})
			}
			for _, pair := range []struct {
				kind  string
				minor int
			}{
				{"card", cardMinor},
				{"renderD", renderMinor},
			} {
				devpath := fmt.Sprintf("/dev/dri/%s%d", pair.kind, pair.minor)
				car.Devices = append(car.Devices, &pluginapi.DeviceSpec{
					HostPath:      devpath,
					ContainerPath: devpath,
					Permissions:   "rw",
				})
			}
		}

		if fromScheduler {
			err = utils.EraseNextDeviceTypeFromAnnotation("amd", *current)
			if err != nil {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, err
			}
		}

		// A regular init container's CUs are free again once it exits, so
		// they stay out of the snapshot and only the pod's union records them.
		steady := !utils.IsRegularInitContainer(current, currentCtr.Name)
		if len(devreq) > 0 {
			hsaCuSets := make([]string, 0, len(devreq))
			for i, d := range devreq {
				totalCUs, err := p.getDeviceTotalCUs(d.UUID)
				if err != nil {
					utils.PodAllocationFailed(nodename, current, NodeLockName)
					return &pluginapi.AllocateResponse{}, err
				}
				baseAllocation, ok := cuAllocationSnapshot[d.UUID]
				if !ok {
					baseAllocation, err = cuallocation.NewAllocation(totalCUs)
					if err != nil {
						utils.PodAllocationFailed(nodename, current, NodeLockName)
						return &pluginapi.AllocateResponse{}, err
					}
					cuAllocationSnapshot[d.UUID] = baseAllocation
				}
				cores := int(d.Usedcores)
				whole := p.isWholeGPU(utils.ContainerDevices{d})
				if cores == 0 {
					if !whole {
						// A memory-only slice (the scheduler's compute sharing)
						// holds no CUs and gets no mask: it runs on every CU of
						// the GPU, also on those other pods hold.
						slicedCU = true
						continue
					}
					// Whole GPU without a core count: take every CU below, as
					// the scheduler's whole GPU does, so a later pod sees the
					// card as taken. It gets no mask either way.
					cores = totalCUs
				}
				if !steady {
					baseAllocation = append(cuallocation.Allocation(nil), baseAllocation...)
				}
				_, deltaAllocation, err := cuallocation.AllocateN(baseAllocation, totalCUs, cores, p.cuMaskUnit(d.UUID, p.kfdNodesDir()))
				if err != nil {
					utils.PodAllocationFailed(nodename, current, NodeLockName)
					return &pluginapi.AllocateResponse{}, fmt.Errorf("allocate cu for %s: %w", d.UUID, err)
				}
				cuList := allocationToIDList(deltaAllocation, totalCUs)
				// HSA_CU_MASK: GPU_list:CU_list[;GPU_list:CU_list]*.
				// Use container-local device index as GPU_list and ID_List as CU_list.
				// A whole GPU owns every CU and gets no mask entry, while still recording its CUs below.
				if !whole {
					hsaCuSets = append(hsaCuSets, fmt.Sprintf("%d:%s", i, cuList))
				}

				slicedCU = slicedCU || !whole
				lists := []map[string]string{podCuAllocList}
				if steady {
					lists = append(lists, podSteadyList)
				}
				for _, list := range lists {
					merged, err := unionIDList(list[d.UUID], deltaAllocation, totalCUs)
					if err != nil {
						utils.PodAllocationFailed(nodename, current, NodeLockName)
						return &pluginapi.AllocateResponse{}, fmt.Errorf("merge pod cu allocation for %s: %w", d.UUID, err)
					}
					list[d.UUID] = merged
				}
			}
			// A container whose GPUs all take their whole GPU or share its CUs
			// runs without a mask.
			if len(hsaCuSets) > 0 {
				car.Envs["HSA_CU_MASK"] = strings.Join(hsaCuSets, ";")
			}
			// ROCr renumbers devices after this list is applied. HSA_CU_MASK uses
			// those container-local indices, so it is built in the same order.
			car.Envs["ROCR_VISIBLE_DEVICES"] = rocrVisibleList(rocrVisibleDevices, renderMinors)
			// HIP/Ray/PyTorch read HIP_VISIBLE_DEVICES (CUDA-compatible semantics).
			// Ray errors if only ROCR_VISIBLE_DEVICES is set; inject matching
			// container-local indices so both layers agree after ROCr renumbering.
			hipVisibleDevices := make([]string, len(rocrVisibleDevices))
			for i := range rocrVisibleDevices {
				hipVisibleDevices[i] = strconv.Itoa(i)
			}
			car.Envs["HIP_VISIBLE_DEVICES"] = strings.Join(hipVisibleDevices, ",")
			// The hook only enforces slices and needs glibc >= 2.34, so whole-GPU
			// requests must not depend on it.
			if !p.isWholeGPU(devreq) {
				auditCompatible := true
				if p.libcheckInspector != nil {
					libc, checkErr := p.libcheckInspector.Inspect(ctx, currentCtr.Image)
					if checkErr != nil {
						utils.PodAllocationFailed(nodename, current, NodeLockName)
						return &pluginapi.AllocateResponse{}, fmt.Errorf("verify LD_AUDIT compatibility of image %q: %w", currentCtr.Image, checkErr)
					}
					auditCompatible = libc.AuditCompatible()
					if !auditCompatible {
						// LD_AUDIT cannot enforce the memory limit on this
						// image, but the dmem cgroup backend caps VRAM at
						// the driver and needs neither LD_AUDIT nor glibc
						// (Project-HAMi/amd-hami-core#6). Fail closed only
						// when that fallback isn't actually available for
						// every requested device; otherwise the limit is
						// still a hard kernel-enforced cap, just without
						// libamvgpu's hipMemGetInfo override.
						dmemFallback := p.dmemEnabled
						for i := 0; dmemFallback && i < len(devreq); i++ {
							if _, ok := p.dmemRegion(devreq[i].UUID); !ok {
								dmemFallback = false
							}
						}
						if !dmemFallback {
							utils.PodAllocationFailed(nodename, current, NodeLockName)
							return &pluginapi.AllocateResponse{}, fmt.Errorf("image %q uses %s; LD_AUDIT cannot enforce the memory limit and no dmem cgroup fallback is available, refusing to start unprotected", currentCtr.Image, libc)
						}
					}
				}
				if auditCompatible {
					// libamvgpu reads one limit per container-local device index.
					for i, d := range devreq {
						car.Envs[fmt.Sprintf("HIP_DEVICE_MEMORY_LIMIT_%d", i)] = fmt.Sprintf("%vm", d.Usedmem)
					}
					// Containers that mount the same /tmp must not share limits and usage.
					car.Envs["HIP_DEVICE_MEMORY_SHARED_CACHE"] = fmt.Sprintf("/tmp/hipdevshr-%s-%s.cache", current.UID, currentCtr.Name)
					car.Envs["LD_AUDIT"] = "/usr/local/vgpu/libamvgpu.so"
					if p.hipLogLevel > 0 {
						car.Envs["LIBHIP_LOG_LEVEL"] = strconv.Itoa(p.hipLogLevel)
					}
					if memoryScaling > 1 {
						car.Envs["HIP_OVERSUBSCRIBE"] = "true"
					}
					// Mount the hook only where it is loaded, so whole-GPU
					// pods start even when no hook is installed on the node.
					car.Mounts = append(car.Mounts, &pluginapi.Mount{
						ContainerPath: "/usr/local/vgpu/libamvgpu.so",
						HostPath:      hostHookPath + "/vgpu/libamvgpu.so",
						ReadOnly:      true,
					})
				}
				if p.dmemEnabled && trackedPod {
					// The pod's cgroup can take several seconds to appear
					// after binding (measured up to ~7s on a real RKE2
					// node), well past what Allocate should ever block for.
					// Apply the cap in the background; libamvgpu's
					// HIP_DEVICE_MEMORY_LIMIT_<i> above is already the
					// synchronous enforcement path when auditCompatible.
					// Skipped without a HAMi-tracked pod: there is no real
					// namespace/name/UID to resolve a cgroup path from.
					podNamespace, podName, podUID, qos := current.Namespace, current.Name, string(current.UID), current.Status.QOSClass
					for _, d := range devreq {
						d.Usedmem = podMemory(current, d)
						go p.applyDmemCap(podNamespace, podName, podUID, qos, d)
					}
				}
			}
		}

		response.ContainerResponses = append(response.ContainerResponses, &car)
	}

	// Whole-GPU allocations own the full card; their CU occupancy is not
	// shared, so there is nothing to persist and no node lock to check.
	if len(podCuAllocList) > 0 && slicedCU {
		annotations := map[string]string{}
		for key, list := range map[string]map[string]string{utils.CuAllocation: podCuAllocList, utils.CuAllocationSteady: podSteadyList} {
			b, err := json.Marshal(list)
			if err != nil {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				return &pluginapi.AllocateResponse{}, fmt.Errorf("marshal %s: %w", key, err)
			}
			annotations[key] = string(b)
		}
		if err := p.validateNodeLockOwner(ctx, nodename, current); err != nil {
			utils.PodAllocationFailed(nodename, current, NodeLockName)
			return &pluginapi.AllocateResponse{}, err
		}
		if err := utils.PatchPodAnnotations(current, annotations); err != nil {
			// A transport error can be returned after the API server applied the
			// patch. Read back before failing to preserve a durable commit.
			persisted, getErr := p.hasPersistedCUAllocation(ctx, current, annotations)
			if getErr == nil && persisted {
				glog.Warningf("CU allocation annotation patch for %s/%s returned %v after it was persisted", current.Namespace, current.Name, err)
			} else {
				utils.PodAllocationFailed(nodename, current, NodeLockName)
				if getErr != nil {
					return &pluginapi.AllocateResponse{}, fmt.Errorf("patch pod %s annotation: %w (and failed to confirm persisted state: %w)", utils.CuAllocation, err, getErr)
				}
				return &pluginapi.AllocateResponse{}, fmt.Errorf("patch pod %s annotation: %w", utils.CuAllocation, err)
			}
		}
	}

	glog.Infoln("Allocate Response", response.ContainerResponses)
	if trackedPod {
		utils.PodAllocationTrySuccess(nodename, NodeLockName, current)
	}

	return response, nil
}

// applyDmemCap caps d's device at the kernel dmem cgroup controller, a hard
// driver-level VRAM limit independent of libamvgpu (see internal/pkg/dmem).
// Any failure (controller unavailable, GPU not registered, pod cgroup not
// yet created, wrong cgroup driver) is logged and never fails Allocate;
// libamvgpu's HIP_DEVICE_MEMORY_LIMIT_<i> is the enforcement path regardless.
// applyDmemCap runs in its own goroutine, outside Allocate's response path:
// the pod cgroup this writes to can take several seconds to appear after
// binding, far more than Allocate should ever block a container on.
func (p *AMDGPUPlugin) applyDmemCap(podNamespace, podName, podUID string, qos corev1.PodQOSClass, d utils.ContainerDevice) {
	region, ok := p.dmemRegion(d.UUID)
	if !ok {
		return
	}
	podCgroup := dmem.PodCgroupPath(p.cgroupRoot(), podUID, qos)
	limitBytes := int64(d.Usedmem) * 1024 * 1024
	if err := dmem.SetMaxWithRetry(podCgroup, region, limitBytes); err != nil {
		glog.Warningf("dmem: cap %s at %d bytes on %s: %v", region, limitBytes, podCgroup, err)
		return
	}
	glog.Infof("dmem: capped %s at %d bytes on pod %s/%s (%s)", region, limitBytes, podNamespace, podName, podCgroup)
}

// podMemory is the most memory (MiB) the containers of pod may hold on d's GPU
// at once. The dmem cap sits on the pod cgroup, which they all share. Regular
// init containers run one by one, beside the sidecars only.
func podMemory(pod *corev1.Pod, d utils.ContainerDevice) int32 {
	devices, err := utils.DecodePodDevices(map[string]string{"amd": utils.DeviceAllocation}, pod.Annotations)
	if err != nil {
		glog.Warningf("dmem: decode allocation of pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	var initPeak, sidecars, apps int32
	for i, ctr := range devices["amd"] {
		var mem int32
		for _, c := range ctr {
			if c.UUID == d.UUID {
				mem += c.Usedmem
			}
		}
		switch {
		case i >= len(pod.Spec.InitContainers):
			apps += mem
		case utils.IsSidecarContainer(&pod.Spec.InitContainers[i]):
			sidecars += mem
		default:
			initPeak = max(initPeak, mem)
		}
	}
	return max(d.Usedmem, sidecars+max(initPeak, apps))
}

func (p *AMDGPUPlugin) cgroupRoot() string {
	if p.dmemCgroupRoot != "" {
		return p.dmemCgroupRoot
	}
	return dmem.DefaultCgroupRoot
}

// dmemRegion resolves uuid's registered dmem VRAM region, logging (not
// failing) on any lookup problem so callers can treat "" as simply
// unavailable.
func (p *AMDGPUPlugin) dmemRegion(uuid string) (string, bool) {
	if !dmem.Available(p.cgroupRoot()) {
		return "", false
	}
	deviceData, err := p.deviceDataFromAllocationUUID(uuid)
	if err != nil {
		glog.Warningf("dmem: resolve topology for %s: %v", uuid, err)
		return "", false
	}
	if deviceData["dxg"] != nil {
		return "", false
	}
	bdf, ok := deviceData["devID"].(string)
	if !ok || bdf == "" {
		glog.Warningf("dmem: missing PCI BDF for %s", uuid)
		return "", false
	}
	bdf = dmem.NormalizeBDF(bdf)
	region, ok := dmem.Region(p.cgroupRoot(), bdf)
	if !ok {
		glog.Infof("dmem: no VRAM region registered for %s (%s)", uuid, bdf)
		return "", false
	}
	return region, true
}

func (p *AMDGPUPlugin) rebuildCUAllocations(ctx context.Context, nodeName string, skip types.UID) (map[string]cuallocation.Allocation, error) {
	selector := fields.OneTermEqualSelector("spec.nodeName", nodeName).String()
	pods, err := utils.GetClient().CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list Pods: %w", err)
	}
	items := pods.Items[:0]
	for _, pod := range pods.Items {
		if skip == "" || pod.UID != skip {
			items = append(items, pod)
		}
	}
	return p.buildCUAllocations(items)
}

// buildCUAllocations reconstructs device occupancy solely from durable Pod
// annotations. It fails closed if persisted allocations already overlap.
// Once a pod's regular init containers have succeeded, only its steady CUs
// count, as the HAMi scheduler stops counting the init containers then.
func (p *AMDGPUPlugin) buildCUAllocations(pods []corev1.Pod) (map[string]cuallocation.Allocation, error) {
	result := make(map[string]cuallocation.Allocation)
	owners := make(map[string][]string)

	for i := range pods {
		pod := &pods[i]
		if utils.IsPodInTerminatedState(pod) {
			continue
		}
		key := utils.CuAllocation
		if _, ok := pod.Annotations[utils.CuAllocationSteady]; ok && utils.AllRegularInitContainersSucceeded(pod) {
			key = utils.CuAllocationSteady
		}
		if raw := strings.TrimSpace(pod.Annotations[key]); raw == "" || raw == "{}" {
			continue
		}

		podKey := pod.Namespace + "/" + pod.Name
		allocations, err := p.parseCuAllocation(pod.Annotations, key)
		if err != nil {
			return nil, fmt.Errorf("pod %s: %w", podKey, err)
		}
		for uuid, allocation := range allocations {
			totalCUs, err := p.getDeviceTotalCUs(uuid)
			if err != nil {
				return nil, fmt.Errorf("pod %s device %s: %w", podKey, uuid, err)
			}
			current, ok := result[uuid]
			if !ok {
				current, err = cuallocation.NewAllocation(totalCUs)
				if err != nil {
					return nil, fmt.Errorf("initialize device %s allocation: %w", uuid, err)
				}
				result[uuid] = current
				owners[uuid] = make([]string, totalCUs)
			}

			for cu := 0; cu < totalCUs; cu++ {
				word := cu / 64
				bit := uint(cu % 64)
				mask := uint64(1) << bit
				if allocation[word]&mask == 0 {
					continue
				}
				if current[word]&mask != 0 {
					return nil, fmt.Errorf("CU allocation overlap on device %s CU %d between Pods %s and %s", uuid, cu, owners[uuid][cu], podKey)
				}
			}

			updated, err := cuallocation.AddAllocation(current, totalCUs, allocation)
			if err != nil {
				return nil, fmt.Errorf("add Pod %s allocation for device %s: %w", podKey, uuid, err)
			}
			result[uuid] = updated
			for cu := 0; cu < totalCUs; cu++ {
				word := cu / 64
				bit := uint(cu % 64)
				if allocation[word]&(uint64(1)<<bit) != 0 {
					owners[uuid][cu] = podKey
				}
			}
		}
	}

	return result, nil
}

func (p *AMDGPUPlugin) validateNodeLockOwner(ctx context.Context, nodeName string, pod *corev1.Pod) error {
	node, err := utils.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get node %s before CU allocation commit: %w", nodeName, err)
	}
	lockValue, ok := node.Annotations[utils.NodeLockKey]
	if !ok {
		return fmt.Errorf("node %s lock is missing before CU allocation commit", nodeName)
	}
	_, namespace, name, err := utils.ParseNodeLock(lockValue)
	if err != nil {
		return fmt.Errorf("parse node %s lock: %w", nodeName, err)
	}
	if namespace != pod.Namespace || name != pod.Name {
		return fmt.Errorf("node %s lock is owned by %s/%s, not %s/%s", nodeName, namespace, name, pod.Namespace, pod.Name)
	}
	return nil
}

// registeredMemoryMB returns the memory in MiB this plugin registered for the
// card uuid, the same value the HAMi scheduler sized Fit against. A UUID with
// a hard-partition suffix ("<UUID>#spx") resolves like lookupDevice's other
// callers by stripping the suffix first.
func (p *AMDGPUPlugin) registeredMemoryMB(uuid string) (int64, bool) {
	d := p.lookupDevice(stripPartitionModeSuffix(uuid))
	if d == nil || d.Devmem <= 0 {
		return 0, false
	}
	return int64(d.Devmem), true
}

// validateContainerAllocation rejects a scheduler annotation that grants the
// container more memory or compute than its own resource limits request (HAMi
// #3078, #3041). The annotation is only proof of what the scheduler wrote, and
// a forged one must not hand out more than the container spec allows.
func (p *AMDGPUPlugin) validateContainerAllocation(ctx context.Context, ctr *corev1.Container, allocated utils.ContainerDevices) error {
	// The scheduler always books memory. Zero or a negative value would slip
	// under a greater-than limit check and read as a whole GPU.
	for _, d := range allocated {
		if d.Usedmem <= 0 || d.Usedcores < 0 {
			return fmt.Errorf("container %s has an invalid allocation on device %s: memory %d MB, cores %d", ctr.Name, d.UUID, d.Usedmem, d.Usedcores)
		}
	}
	hamiDevice := hamiAMD.InitAMDGPUDevice(p.schedulerAMDConfig(ctx))
	req, err := hamiDevice.GenerateResourceRequests(ctr)
	if err != nil {
		return err
	}
	devs := make(device.ContainerDevices, 0, len(allocated))
	for _, d := range allocated {
		devs = append(devs, device.ContainerDevice{
			UUID:      d.UUID,
			Type:      d.Type,
			Usedmem:   int64(d.Usedmem),
			Usedcores: int64(d.Usedcores),
		})
	}
	// AMD books Usedcores as a CU count, not the requested percentage, so the
	// shared helper compares only memory.
	if err := device.ValidateContainerAllocation(ctr.Name, req, devs, p.registeredMemoryMB, device.CoresVendorEncoded); err != nil {
		return err
	}
	if req.Coresreq == 0 {
		return nil
	}
	for _, d := range allocated {
		info := p.lookupDevice(stripPartitionModeSuffix(d.UUID))
		if info == nil {
			continue
		}
		// HAMi reads cuPerWGP as the float64 it decodes from JSON.
		unit, _ := info.CustomInfo["cuPerWGP"].(int)
		_, limit := hamiDevice.ScoringResources(&device.DeviceUsage{
			Totalmem:   int64(info.Devmem),
			Totalcore:  int64(info.Devcore),
			CustomInfo: map[string]any{"cuPerWGP": float64(unit)},
		}, req)
		// 0 CUs would run without a mask, on every CU of the card.
		if d.Usedcores == 0 || int64(d.Usedcores) > limit {
			return fmt.Errorf("container %s is allocated %d CUs on device %s but requests %d%% of its cores (%d CUs)",
				ctr.Name, d.Usedcores, d.UUID, req.Coresreq, limit)
		}
	}
	return nil
}

// schedulerAMDConfig returns hamiAMDConfig with the defaults the HAMi scheduler
// applies to a container that names no memory or cores, read from its device
// ConfigMap. When that is unreadable, such a container stays unbounded.
func (p *AMDGPUPlugin) schedulerAMDConfig(ctx context.Context) hamiAMD.AMDConfig {
	out := hamiAMDConfig
	if p.schedulerDeviceConfig == "" || utils.GetClient() == nil {
		return out
	}
	namespace, name, ok := strings.Cut(p.schedulerDeviceConfig, "/")
	if !ok || namespace == "" || name == "" {
		glog.Warningf("scheduler device config %q is not namespace/name, ignoring", p.schedulerDeviceConfig)
		return out
	}
	cm, err := utils.GetClient().CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		glog.Warningf("read scheduler device config %s: %v; not bounding by its defaults", p.schedulerDeviceConfig, err)
		return out
	}
	var cfg struct {
		AMD struct {
			DefaultMemory  int64 `json:"defaultMemory"`
			DefaultCores   int64 `json:"defaultCores"`
			ComputeSharing bool  `json:"computeSharing"`
		} `json:"amd"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data["device-config.yaml"]), &cfg); err != nil {
		glog.Warningf("parse scheduler device config %s: %v; not bounding by its defaults", p.schedulerDeviceConfig, err)
		return out
	}
	out.DefaultMemory = cfg.AMD.DefaultMemory
	out.DefaultCores = cfg.AMD.DefaultCores
	out.ComputeSharing = cfg.AMD.ComputeSharing || cfg.AMD.DefaultCores <= 0
	return out
}

// isWholeGPU reports whether every device in the request takes its full GPU.
// The HAMi scheduler writes the full core and memory size for a whole-GPU
// request, while a fallback allocation leaves both at 0.
func (p *AMDGPUPlugin) isWholeGPU(devreq utils.ContainerDevices) bool {
	for _, d := range devreq {
		info := p.lookupDevice(d.UUID)
		if info == nil {
			return false
		}
		if (d.Usedcores > 0 && d.Usedcores < info.Devcore) || (d.Usedmem > 0 && d.Usedmem < info.Devmem) {
			return false
		}
	}
	return true
}

var cpQueuesRe = regexp.MustCompile(`num_cp_queues\s(\d+)`)

var deviceIDRe = regexp.MustCompile(`device_id\s(\d+)`)

var gfxVersionRe = regexp.MustCompile(`gfx_target_version\s(\d+)`)

// cuMaskUnit returns how many CUs HSA_CU_MASK must enable together on a GPU.
// RDNA (gfx10 and later) applies the mask per WGP, two CUs, and silently
// ignores a mask that enables only one CU of a pair; CDNA masks single CUs.
func (p *AMDGPUPlugin) cuMaskUnit(uuid, topoNodesDir string) int {
	data, err := p.deviceDataFromAllocationUUID(uuid)
	if err != nil {
		return 1
	}
	return cuPerWGP(topoNodesDir, data)
}

// deviceCustomInfo builds the custominfo published for a GPU. The scheduler
// rounds core requests to cuPerWGP so it accounts the whole WGPs Allocate
// hands out.
func deviceCustomInfo(bdf, topoNodesDir string, gpu map[string]interface{}) map[string]any {
	// bdf is the standard PCI BDF spelling (domain:bus:device.function).
	// The KFD topology bdf uses a fourth colon-separated component.
	info := map[string]any{"pciBDF": strings.ToLower(bdf), "cuPerWGP": cuPerWGP(topoNodesDir, gpu)}
	if q, ok := computeQueues(topoNodesDir, gpu); ok {
		info["computeQueues"] = q
	}
	return info
}

// DXG exposes the same architecture through ROCDXG without a KFD node.
func gfxVersion(topoNodesDir string, gpu map[string]interface{}) int64 {
	if dxg, ok := gpu["dxg"].(amdgpu.DXGInfo); ok {
		return dxg.GFXVersion
	}
	nodeId, _ := gpu["nodeId"].(int)
	v, _ := amdgpu.ParseTopologyProperties(filepath.Join(topoNodesDir, strconv.Itoa(nodeId), "properties"), gfxVersionRe)
	return v
}

// cuPerWGP returns the CU mask granularity: 2 on gfx10 and later.
func cuPerWGP(topoNodesDir string, gpu map[string]interface{}) int {
	if gfxVersion(topoNodesDir, gpu) >= 100000 {
		return 2
	}
	return 1
}

// computeQueues returns the user compute queue (HQD) slots reported for a
// GPU node. Processes sharing a GPU beyond these slots contend for dispatch.
func computeQueues(topoNodesDir string, gpu map[string]interface{}) (int64, bool) {
	if dxg, ok := gpu["dxg"].(amdgpu.DXGInfo); ok {
		return dxg.ComputeQueues, dxg.ComputeQueues > 0
	}
	nodeId, _ := gpu["nodeId"].(int)
	q, err := amdgpu.ParseTopologyProperties(filepath.Join(topoNodesDir, strconv.Itoa(nodeId), "properties"), cpQueuesRe)
	return q, err == nil && q > 0
}

// lookupDevice finds the registered device for an AMD SMI UUID or a kubelet
// split id ("<bdf>#<slot>"), which only matches the registered pciBDF. An XCP
// partition ("amdgpu_xcp_<n>#<type>") is registered under its ROCr UUID.
func (p *AMDGPUPlugin) lookupDevice(uuid string) *utils.DeviceInfo {
	bdf := strings.SplitN(uuid, "#", 2)[0]
	p.mu.RLock()
	cache := p.deviceCache
	if strings.HasPrefix(bdf, "amdgpu_xcp_") {
		uuid = p.bdfToROCrUUID[bdf]
		bdf = uuid
	}
	p.mu.RUnlock()
	for _, d := range cache {
		if d == nil {
			continue
		}
		if d.ID == uuid {
			return d
		}
		if pciBDF, ok := d.CustomInfo["pciBDF"].(string); ok && bdf != uuid && pciBDF == bdf {
			return d
		}
	}
	return nil
}

func (p *AMDGPUPlugin) getDeviceTotalCUs(uuid string) (int, error) {
	d := p.lookupDevice(uuid)
	if d == nil {
		return 0, fmt.Errorf("device %s not found in device cache", uuid)
	}
	if d.Devcore <= 0 {
		return 0, fmt.Errorf("invalid cu count for device %s: %d", uuid, d.Devcore)
	}
	return int(d.Devcore), nil
}

func (p *AMDGPUPlugin) hasPersistedCUAllocation(ctx context.Context, pod *corev1.Pod, expected map[string]string) (bool, error) {
	refreshed, err := utils.GetClient().CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	for key, value := range expected {
		if refreshed.Annotations[key] != value {
			return false, nil
		}
	}
	return true, nil
}

// unionIDList returns the ID_List of list plus delta. Unlike AddAllocation it
// accepts bits both already hold: an app container may reuse the CUs of the
// pod's init containers.
func unionIDList(list string, delta cuallocation.Allocation, totalCUs int) (string, error) {
	allocation, err := idListToAllocation(list, totalCUs)
	if err != nil {
		return "", err
	}
	for i := range allocation {
		if i < len(delta) {
			allocation[i] |= delta[i]
		}
	}
	return allocationToIDList(allocation, totalCUs), nil
}

// addIDLists marks the CUs of lists, keyed by device, as taken in snapshot.
func (p *AMDGPUPlugin) addIDLists(snapshot map[string]cuallocation.Allocation, lists map[string]string) error {
	for uuid, list := range lists {
		totalCUs, err := p.getDeviceTotalCUs(uuid)
		if err != nil {
			return err
		}
		allocation, err := idListToAllocation(list, totalCUs)
		if err != nil {
			return fmt.Errorf("device %s: %w", uuid, err)
		}
		if snapshot[uuid] == nil {
			snapshot[uuid] = make(cuallocation.Allocation, len(allocation))
		}
		if _, err := cuallocation.AddAllocation(snapshot[uuid], totalCUs, allocation); err != nil {
			return fmt.Errorf("device %s: %w", uuid, err)
		}
	}
	return nil
}

// rocrVisibleList joins ROCr UUIDs for ROCR_VISIBLE_DEVICES. A GPU without
// one is named by its index among the container's GPUs, which ROCr enumerates
// in KFD node order.
// ponytail: render minor order stands in for KFD node order; read node ids if they ever diverge.
func rocrVisibleList(uuids []string, renderMinors []int) string {
	out := make([]string, len(uuids))
	for i, u := range uuids {
		if u != "" {
			out[i] = u
			continue
		}
		idx := 0
		for _, m := range renderMinors {
			if m < renderMinors[i] {
				idx++
			}
		}
		out[i] = strconv.Itoa(idx)
	}
	return strings.Join(out, ",")
}

// allocationToIDList converts a CU bitmap to ID_List grammar used by HSA_CU_MASK, e.g. "0-3,8,10-12".
func allocationToIDList(allocation cuallocation.Allocation, totalCUs int) string {
	if totalCUs <= 0 || len(allocation) == 0 {
		return "0"
	}
	ids := make([]int, 0)
	for i := 0; i < totalCUs; i++ {
		word := i / 64
		bit := uint(i % 64)
		if word >= len(allocation) {
			break
		}
		if (allocation[word] & (uint64(1) << bit)) != 0 {
			ids = append(ids, i)
		}
	}
	if len(ids) == 0 {
		return "0"
	}
	parts := make([]string, 0, len(ids))
	start := ids[0]
	prev := ids[0]
	flush := func(s, e int) {
		if s == e {
			parts = append(parts, fmt.Sprintf("%d", s))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", s, e))
		}
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] == prev+1 {
			prev = ids[i]
			continue
		}
		flush(start, prev)
		start = ids[i]
		prev = ids[i]
	}
	flush(start, prev)
	return strings.Join(parts, ",")
}

// idListToAllocation parses ID_List grammar (e.g. "0-3,8,10-12") into bitmap allocation.
func idListToAllocation(s string, totalCUs int) (cuallocation.Allocation, error) {
	allocation, err := cuallocation.NewAllocation(totalCUs)
	if err != nil {
		return nil, err
	}
	str := strings.TrimSpace(s)
	if str == "" {
		return allocation, nil
	}
	for _, part := range strings.Split(str, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "-") {
			bounds := strings.Split(part, "-")
			if len(bounds) != 2 {
				return nil, fmt.Errorf("invalid ID range %q", part)
			}
			start, err := strconv.Atoi(strings.TrimSpace(bounds[0]))
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q: %w", part, err)
			}
			end, err := strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q: %w", part, err)
			}
			if start < 0 || end < start || end >= totalCUs {
				return nil, fmt.Errorf("range out of bounds %q for totalCUs=%d", part, totalCUs)
			}
			for i := start; i <= end; i++ {
				word := i / 64
				bit := uint(i % 64)
				allocation[word] |= uint64(1) << bit
			}
			continue
		}
		id, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("invalid CU id %q: %w", part, err)
		}
		if id < 0 || id >= totalCUs {
			return nil, fmt.Errorf("CU id out of bounds %d for totalCUs=%d", id, totalCUs)
		}
		word := id / 64
		bit := uint(id % 64)
		allocation[word] |= uint64(1) << bit
	}
	return allocation, nil
}

// parseCuAllocation decodes the CU annotation key (utils.CuAllocation or
// utils.CuAllocationSteady) as JSON:
//
//	{ "<device-uuid>": "<ID_List>", ... }
//
// device-uuid must match DeviceInfo.ID and ID_List follows grammar like "0-3,8,10-12".
func (p *AMDGPUPlugin) parseCuAllocation(annotations map[string]string, key string) (map[string]cuallocation.Allocation, error) {
	if annotations == nil {
		return nil, fmt.Errorf("nil annotations")
	}
	raw := strings.TrimSpace(annotations[key])
	if raw == "" {
		return nil, fmt.Errorf("empty %s", key)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("parse %s JSON: %w", key, err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("no entries in %s", key)
	}
	out := make(map[string]cuallocation.Allocation, len(m))
	for uuid, idList := range m {
		if uuid == "" {
			return nil, fmt.Errorf("empty device uuid key in %s", key)
		}
		if p.lookupDevice(uuid) == nil && !p.mayAliasRegistered(uuid) {
			// The GPU left the node or cannot be read. Nothing can be placed on
			// it, so its CUs must not fail every Allocate on the other GPUs.
			glog.Warningf("ignoring the CUs held on GPU %s: it is not registered", uuid)
			continue
		}
		totalCUs, err := p.getDeviceTotalCUs(uuid)
		if err != nil {
			return nil, fmt.Errorf("device %q total CU lookup failed: %w", uuid, err)
		}
		alloc, err := idListToAllocation(idList, totalCUs)
		if err != nil {
			return nil, fmt.Errorf("device %q: %w", uuid, err)
		}
		out[uuid] = alloc
	}
	return out, nil
}

// mayAliasRegistered reports whether an unknown device id can name CUs of a
// registered GPU, left by another operating mode: "<uuid>#<type>" ids, or an
// XCP partition's ROCr UUID while its parent is registered whole.
func (p *AMDGPUPlugin) mayAliasRegistered(uuid string) bool {
	return strings.Contains(uuid, "#") || (p.operatingMode != "partition" && strings.HasPrefix(uuid, "GPU-"))
}

// AMDGPULister connects this plugin to the device plugin Manager: the
// Manager uses it to obtain the resource namespace, discover the available
// resources and instantiate a plugin for each of them.
type AMDGPULister struct {
	ResUpdateChan chan dpm.PluginNameList
	Heartbeat     chan bool
	// AllocatorPolicy is besteffort (default), binpack or spread.
	AllocatorPolicy string
	// SplitCount overrides how many workloads may share one GPU when > 0.
	SplitCount int
	// ReportNodeCapacity publishes the healthy GPUs' memory and compute units as node capacity.
	ReportNodeCapacity bool
	// DeviceMemoryScaling multiplies the VRAM each GPU registers; above 1 enables oversubscription.
	DeviceMemoryScaling float64
	// CDISpecDir enables CDI device injection with specs written there.
	CDISpecDir string
	// DmemBackend additionally caps sliced allocations through the kernel
	// dmem cgroup controller when available.
	DmemBackend bool
	// HipLogLevel is LIBHIP_LOG_LEVEL for the pods that load libamvgpu; 0 leaves its default.
	HipLogLevel int
	// MuslFailClosed refuses a sliced allocation whose image is not
	// LD_AUDIT-compatible, instead of silently running it unprotected.
	MuslFailClosed bool
	// CtrPath and ContainerdSocket locate the ctr binary and containerd
	// socket this pod's own mount namespace can see, used only when
	// MuslFailClosed is set.
	CtrPath, ContainerdSocket string
	// SchedulerDeviceConfig is the namespace/name of the HAMi scheduler device
	// ConfigMap read for its amd defaults; empty disables the lookup.
	SchedulerDeviceConfig string
}

// GetResourceNamespace must return namespace (vendor ID) of implemented Lister. e.g. for
// resources in format "color.example.com/<color>" that would be "color.example.com".
func (l *AMDGPULister) GetResourceNamespace() string {
	return "amd.com"
}

// Discover notifies manager with a list of currently available resources in its namespace.
// e.g. if "color.example.com/red" and "color.example.com/blue" are available in the system,
// it would pass PluginNameList{"red", "blue"} to given channel. In case list of
// resources is static, it would use the channel only once and then return. In case the list is
// dynamic, it could block and pass a new list each times resources changed. If blocking is
// used, it should check whether the channel is closed, i.e. Discover should stop.
func (l *AMDGPULister) Discover(pluginListCh chan dpm.PluginNameList) {
	for {
		select {
		case newResourcesList := <-l.ResUpdateChan: // New resources found
			pluginListCh <- newResourcesList
		case <-pluginListCh: // Stop message received
			// Stop resourceUpdateCh
			return
		}
	}
}

// NewPlugin instantiates a plugin implementation. It is given the last name of the resource,
// e.g. for resource name "color.example.com/red" that would be "red". It must return valid
// implementation of a PluginInterface.
func (l *AMDGPULister) NewPlugin(resourceLastName string) dpm.PluginInterface {
	if l.SplitCount > 0 {
		splitCount = l.SplitCount
	}
	reportNodeCapacity = l.ReportNodeCapacity
	if l.DeviceMemoryScaling > 0 {
		memoryScaling = l.DeviceMemoryScaling
	}
	policy, err := allocator.NewPolicy(l.AllocatorPolicy)
	if err != nil {
		glog.Errorf("%v; using besteffort", err)
		policy = allocator.NewBestEffortPolicy()
	}
	options := []AMDGPUPluginOption{
		WithHeartbeat(l.Heartbeat),
		WithResource(resourceLastName),
		WithAllocator(policy),
		WithCDISpecDir(l.CDISpecDir),
		WithDmemBackend(l.DmemBackend && dmemUsable()),
		WithHipLogLevel(l.HipLogLevel),
		WithMuslFailClosed(l.MuslFailClosed, l.CtrPath, l.ContainerdSocket),
		WithSchedulerDeviceConfig(l.SchedulerDeviceConfig),
	}
	return NewAMDGPUPlugin(options...)
}

// reportHealthChanges records a node Event for each GPU that turned unhealthy,
// left the registration or came back since the last registration.
func (p *AMDGPUPlugin) reportHealthChanges(node *corev1.Node, devices []*utils.DeviceInfo) {
	p.mu.Lock()
	events, next := healthTransitions(p.gpuStates, devices)
	p.gpuStates = next
	p.mu.Unlock()
	for _, ev := range events {
		glog.Warningf("%s: %s", ev.Reason, ev.Message)
		emitNodeEvent(node, ev)
	}
}

// ClearRegistration empties the GPU registration a previous run left on the
// node, for the case where no GPU is served any more (all excluded, or gone):
// without it the scheduler keeps placing pods on GPUs that kubelet no longer
// offers. A node that was never registered is left alone.
func ClearRegistration() error {
	if utils.GetClient() == nil {
		utils.InitGlobalClient()
	}
	node, err := utils.GetNode(os.Getenv(utils.NodeNameEnvName))
	if err != nil {
		return err
	}
	if _, registered := node.Annotations[registerAnnosKey]; !registered {
		return nil
	}
	glog.Infof("no GPU left to serve: clearing the stale %s registration", registerAnnosKey)
	return utils.PatchNodeAnnotations(node, map[string]string{registerAnnosKey: marshalNodeDevices([]*utils.DeviceInfo{})})
}

// addXGMIPeers records, per GPU, the PCI BDFs of the other registered GPUs it
// reaches over XGMI, so the scheduler can keep a multi-GPU pod inside one fully
// linked group. nodeIDs[i] is the KFD node of devices[i]. The partitions of one
// GPU share its BDF, so they report the other GPUs and not each other.
func addXGMIPeers(devices []*utils.DeviceInfo, nodeIDs []int, topoNodesDir string) {
	nodeBDF := make(map[int]string, len(devices))
	for i, d := range devices {
		if bdf, _ := d.CustomInfo["pciBDF"].(string); bdf != "" {
			nodeBDF[nodeIDs[i]] = strings.ToLower(bdf)
		}
	}
	for i, d := range devices {
		if peers := xgmiPeers(topoNodesDir, nodeIDs[i], nodeBDF); len(peers) > 0 {
			d.CustomInfo["xgmiPeers"] = peers
		}
	}
}
