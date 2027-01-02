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

// Package amdgpu is a collection of utility functions to access various properties
// of AMD GPU via Linux kernel interfaces like sysfs and ioctl (using libdrm.)
package amdgpu

// #cgo pkg-config: libdrm libdrm_amdgpu
// #include <stdint.h>
// #include <xf86drm.h>
// #include <drm.h>
// #include <amdgpu.h>
// #include <amdgpu_drm.h>
// // Older distribution libdrm headers do not define these newer families;
// // use the kernel UAPI values so the GPUs are still recognized.
// #ifndef AMDGPU_FAMILY_GC_11_0_0
// #define AMDGPU_FAMILY_GC_11_0_0 145
// #endif
// #ifndef AMDGPU_FAMILY_GC_11_0_1
// #define AMDGPU_FAMILY_GC_11_0_1 148
// #endif
// #ifndef AMDGPU_FAMILY_GC_10_3_6
// #define AMDGPU_FAMILY_GC_10_3_6 149
// #endif
// #ifndef AMDGPU_FAMILY_GC_10_3_7
// #define AMDGPU_FAMILY_GC_10_3_7 151
// #endif
// #ifndef AMDGPU_FAMILY_GC_11_5_0
// #define AMDGPU_FAMILY_GC_11_5_0 150
// #endif
// #ifndef AMDGPU_FAMILY_GC_12_0_0
// #define AMDGPU_FAMILY_GC_12_0_0 152
// #endif
//
// static int amdgpu_query_device_capacity(amdgpu_device_handle dev,
//                                         uint64_t *vram_bytes,
//                                         uint32_t *cu_count) {
//     struct amdgpu_gpu_info gpu_info = {0};
//     int rc = amdgpu_query_gpu_info(dev, &gpu_info);
//     if (rc < 0) {
//         return rc;
//     }
//
//     struct drm_amdgpu_info_vram_gtt memory_info = {0};
//     rc = amdgpu_query_info(dev, AMDGPU_INFO_MEMORY, sizeof(memory_info),
//                            &memory_info);
//     if (rc < 0) {
//         return rc;
//     }
//
//     *vram_bytes = memory_info.vram_size;
//     *cu_count = gpu_info.cu_active_number;
//     return 0;
// }
import "C"
import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/golang/glog"
)

// FamilyIDtoString converts AMDGPU_FAMILY_* into string
// AMDGPU_FAMILY_* as defined in https://github.com/torvalds/linux/blob/master/include/uapi/drm/amdgpu_drm.h#L986
func FamilyIDtoString(familyId uint32) (string, error) {
	switch familyId {
	case C.AMDGPU_FAMILY_SI:
		return "SI", nil
	case C.AMDGPU_FAMILY_CI:
		return "CI", nil
	case C.AMDGPU_FAMILY_KV:
		return "KV", nil
	case C.AMDGPU_FAMILY_VI:
		return "VI", nil
	case C.AMDGPU_FAMILY_CZ:
		return "CZ", nil
	case C.AMDGPU_FAMILY_AI:
		return "AI", nil
	case C.AMDGPU_FAMILY_RV:
		return "RV", nil
	case C.AMDGPU_FAMILY_NV:
		return "NV", nil
	case C.AMDGPU_FAMILY_VGH:
		return "VGH", nil
	case C.AMDGPU_FAMILY_GC_11_0_0:
		return "GC_11_0_0", nil
	case C.AMDGPU_FAMILY_YC:
		return "YC", nil
	case C.AMDGPU_FAMILY_GC_11_0_1:
		return "GC_11_0_1", nil
	case C.AMDGPU_FAMILY_GC_10_3_6:
		return "GC_10_3_6", nil
	case C.AMDGPU_FAMILY_GC_10_3_7:
		return "GC_10_3_7", nil
	case C.AMDGPU_FAMILY_GC_11_5_0:
		return "GC_11_5_0", nil
	case C.AMDGPU_FAMILY_GC_12_0_0:
		return "GC_12_0_0", nil
	default:
		ret := ""
		err := fmt.Errorf("unknown family ID: %d", familyId)
		return ret, err
	}

}

func GetCardFamilyName(cardName string) (string, error) {
	devHandle, err := openAMDGPU(cardName)
	if err != nil {
		return "", err
	}
	defer C.amdgpu_device_deinitialize(devHandle)

	var info C.struct_amdgpu_gpu_info
	rc := C.amdgpu_query_gpu_info(devHandle, &info)

	if rc < 0 {
		return "", fmt.Errorf("fail to get family ID %s: %d", cardName, rc)
	}

	return FamilyIDtoString(uint32(info.family_id))
}

// DeviceCapacity describes the physical capacity HAMI needs for AMD vGPU
// scheduling. VRAM is reported in MiB, while CUCount is the active CU count.
type DeviceCapacity struct {
	VRAMMiB int32
	CUCount int32
}

// PartitionCapacity divides whole-GPU capacity across a GPU's XCP partitions.
// Floor division under-advertises rather than over-committing.
func PartitionCapacity(whole DeviceCapacity, partitions int) DeviceCapacity {
	if partitions > 1 {
		whole.VRAMMiB /= int32(partitions)
		whole.CUCount /= int32(partitions)
	}
	return whole
}

// GetDeviceCapacity reads VRAM and active CU count through libdrm_amdgpu for
// one DRM card. It intentionally avoids node-scoped labels so heterogeneous
// nodes and SR-IOV virtual functions retain per-device values.
func GetDeviceCapacity(cardName string) (DeviceCapacity, error) {
	devHandle, err := openAMDGPU(cardName)
	if err != nil {
		return DeviceCapacity{}, err
	}
	defer C.amdgpu_device_deinitialize(devHandle)

	var vramBytes C.uint64_t
	var cuCount C.uint32_t
	if rc := C.amdgpu_query_device_capacity(devHandle, &vramBytes, &cuCount); rc < 0 {
		return DeviceCapacity{}, fmt.Errorf("query device capacity for %s: %d", cardName, rc)
	}

	return newDeviceCapacity(cardName, uint64(vramBytes), uint32(cuCount))
}

func newDeviceCapacity(cardName string, vramBytes uint64, cuCount uint32) (DeviceCapacity, error) {
	vramMiB := vramBytes / (1024 * 1024)
	if vramMiB == 0 || cuCount == 0 || vramMiB > uint64(^uint32(0)>>1) || uint64(cuCount) > uint64(^uint32(0)>>1) {
		return DeviceCapacity{}, fmt.Errorf("invalid device capacity for %s: vram=%d bytes cu=%d", cardName, vramBytes, cuCount)
	}
	return DeviceCapacity{VRAMMiB: int32(vramMiB), CUCount: int32(cuCount)}, nil
}

func GetDevIdsFromTopology(topoRootParam ...string) map[int]string {
	topoRoot := "/sys/class/kfd/kfd"
	if len(topoRootParam) == 1 {
		topoRoot = topoRootParam[0]
	}

	renderDevIds := make(map[int]string)
	nodeFiles, _ := filepath.Glob(topoRoot + "/topology/nodes/*/properties")
	for _, nodeFile := range nodeFiles {
		glog.V(4).Info("Parsing " + nodeFile)
		v, e := ParseTopologyProperties(nodeFile, topoDrmRenderMinorRe)
		if e != nil {
			glog.Error(e)
			continue
		}

		if v <= 0 {
			continue
		}

		locationId, e := ParseTopologyProperties(nodeFile, topoLocationIdRe)
		if e != nil {
			glog.Error(e)
			continue
		}
		domain, e := ParseTopologyProperties(nodeFile, topoDomainRe)
		if e != nil {
			glog.Error(e)
			continue
		}

		// the low three bits number an MI300 XCP partition rather than the
		// PCI function, so every partition maps to its parent GPU's BDF
		dev := (locationId >> 3) & 0x1f
		bus := (locationId >> 8) & 0xff
		devID := fmt.Sprintf("%04x:%02x:%02x:0", domain, bus, dev)
		renderDevIds[int(v)] = devID
	}

	return renderDevIds
}

// readPartition returns the lowercased content of a partition sysfs file, or "" if it does not exist
func readPartition(file string) (string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.ToLower(strings.TrimSpace(string(data))), err
}

// GetAMDGPUs return a map of AMD GPU on a node identified by the part of the pci address
// sysfsRoot overrides /sys for tests that discover from a captured tree.
func GetAMDGPUs(sysfsRoot ...string) map[string]map[string]interface{} {
	return getAMDGPUs(false, sysfsRoot...)
}

// GetPluginGPUs includes DXG devices alongside the native GPUs used by the labeller.
func GetPluginGPUs(sysfsRoot ...string) map[string]map[string]interface{} {
	return getAMDGPUs(true, sysfsRoot...)
}

func getAMDGPUs(includeDXG bool, sysfsRoot ...string) map[string]map[string]interface{} {
	root := "/sys"
	if len(sysfsRoot) == 1 {
		root = sysfsRoot[0]
	}
	// A captured sysfs tree must never probe the host GPU.
	dxg := includeDXG && root == "/sys" && DXGAvailable()
	if _, err := os.Stat(filepath.Join(root, "module/amdgpu/drivers/")); err != nil && !dxg {
		glog.Fatalf("amdgpu driver unavailable. exiting with exit code 2. error: %s", err)
	}

	kfd := filepath.Join(root, "class/kfd/kfd")
	gpus := discoverGPUs(root, GetDevIdsFromTopology(kfd), GetNodeIdsFromTopology(kfd))
	if dxg && !slices.Contains(excluded, DXGBDF) {
		discoverDXG(gpus)
	}
	return withoutExcluded(gpus, excluded)
}

// excluded lists GPUs the plugin leaves out: PCI BDFs ("0000:06:00.0") or DRM cards ("card1").
var excluded []string

// SetExcluded sets the GPUs that GetAMDGPUs leaves out, so a node can keep one for the host.
func SetExcluded(ids []string) {
	excluded = excluded[:0]
	for _, id := range ids {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			excluded = append(excluded, id)
		}
	}
}

func withoutExcluded(gpus map[string]map[string]interface{}, ids []string) map[string]map[string]interface{} {
	if len(ids) == 0 {
		return gpus
	}
	named := func(key string) bool {
		card, _ := gpus[key]["card"].(int)
		return slices.Contains(ids, strings.ToLower(key)) || slices.Contains(ids, fmt.Sprintf("card%d", card))
	}
	// XCP partitions carry the devID of the GPU they are part of.
	parents := map[any]bool{}
	for key, data := range gpus {
		if devID := data["devID"]; devID != nil && !strings.HasPrefix(key, "amdgpu_xcp_") && named(key) {
			parents[devID] = true
		}
	}
	kept := make(map[string]map[string]interface{}, len(gpus))
	for key, data := range gpus {
		card, _ := data["card"].(int)
		if named(key) || parents[data["devID"]] {
			glog.Infof("GPU %s (card%d) is excluded and not registered", key, card)
			continue
		}
		kept[key] = data
	}
	return kept
}

// drmNodes returns the card and render minors under a device's drm directory;
// ok is false when the device has no render node.
func drmNodes(path string) (card, renderD int, ok bool) {
	devPaths, _ := filepath.Glob(path + "/drm/*")
	for _, devPath := range devPaths {
		name := filepath.Base(devPath)
		if n, found := strings.CutPrefix(name, "renderD"); found {
			renderD, _ = strconv.Atoi(n)
			ok = true
		} else if n, found := strings.CutPrefix(name, "card"); found {
			card, _ = strconv.Atoi(n)
		}
	}
	return card, renderD, ok
}

func discoverGPUs(sysRoot string, renderDevIds map[int]string, renderNodeIds map[int]int) map[string]map[string]interface{} {
	devices := make(map[string]map[string]interface{})

	//ex: /sys/module/amdgpu/drivers/pci:amdgpu/0000:19:00.0
	matches, _ := filepath.Glob(sysRoot + pciGPUGlob)
	for _, path := range matches {
		computePartitionFile := filepath.Join(path, "current_compute_partition")
		memoryPartitionFile := filepath.Join(path, "current_memory_partition")
		numaNodeFile := filepath.Join(path, "numa_node")

		// partition files exist only on CDNA; a missing file is not an error
		computePartitionType, err := readPartition(computePartitionFile)
		if err != nil {
			glog.Warningf("Failed to read 'current_compute_partition' file at %s: %s", computePartitionFile, err)
		}
		memoryPartitionType, err := readPartition(memoryPartitionFile)
		if err != nil {
			glog.Warningf("Failed to read 'current_memory_partition' file at %s: %s", memoryPartitionFile, err)
		}

		// SR-IOV VFs report a compute partition but cannot change it, and have
		// no available_compute_partition file.
		partitionFixed := computePartitionType != "" && !fileExists(filepath.Join(path, "available_compute_partition"))

		data, err := os.ReadFile(numaNodeFile)
		if err != nil {
			glog.Warningf("Failed to read 'numa_node' file at %s: %s", numaNodeFile, err)
			continue
		}
		numaNode, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			glog.Warningf("Failed to convert 'numa_node' value to int: %s", err)
			continue
		}

		glog.Info(path)
		card, renderD, ok := drmNodes(path)
		if !ok {
			glog.Warningf("Skipping %s: no DRM render node", path)
			continue
		}
		// add devID so that we can identify later which gpu should get reported under which resource type
		devices[filepath.Base(path)] = map[string]interface{}{"card": card, "renderD": renderD, "devID": renderDevIds[renderD], "computePartitionType": computePartitionType, "computePartitionFixed": partitionFixed, "memoryPartitionType": memoryPartitionType, "numaNode": numaNode, "nodeId": renderNodeIds[renderD]}
	}

	// certain products have additional devices (such as MI300's partitions)
	//ex: /sys/devices/platform/amdgpu_xcp_30
	platformMatches, _ := filepath.Glob(sysRoot + "/devices/platform/amdgpu_xcp_*")
	for _, path := range platformMatches {
		glog.Info(path)
		card, renderD, ok := drmNodes(path)
		// some visible renderD are not valid; validity depends on KFD topology
		devID, exists := renderDevIds[renderD]
		if !ok || !exists {
			continue
		}

		// take the partition types from the real GPU or another partition with the same devID
		computePartitionType, memoryPartitionType := "", ""
		partitionFixed := false
		numaNode, found := -1, false // -1 is also what a GPU without a NUMA node reports
		for _, device := range devices {
			if device["devID"] == devID && device["computePartitionType"].(string) != "" && device["memoryPartitionType"].(string) != "" {
				computePartitionType = device["computePartitionType"].(string)
				memoryPartitionType = device["memoryPartitionType"].(string)
				partitionFixed, _ = device["computePartitionFixed"].(bool)
				numaNode, found = device["numaNode"].(int), true
				break
			}
		}
		if !found {
			continue
		}
		devices[filepath.Base(path)] = map[string]interface{}{"card": card, "renderD": renderD, "devID": devID, "computePartitionType": computePartitionType, "computePartitionFixed": partitionFixed, "memoryPartitionType": memoryPartitionType, "numaNode": numaNode, "nodeId": renderNodeIds[renderD]}
	}
	glog.Infof("Devices map: %v", devices)
	return devices
}

func UniquePartitionConfigCount(devices map[string]map[string]interface{}) map[string]int {
	partitionCountMap := make(map[string]int)

	for _, device := range devices {
		computePartitionType := device["computePartitionType"].(string)
		memoryPartitionType := device["memoryPartitionType"].(string)

		// A GPU whose partition cannot change (an SR-IOV VF) is not a
		// partitioned GPU: it keeps the plain "gpu" resource name.
		if fixed, _ := device["computePartitionFixed"].(bool); fixed {
			continue
		}
		if computePartitionType != "" && memoryPartitionType != "" {
			overallPartition := computePartitionType + "_" + memoryPartitionType
			partitionCountMap[overallPartition]++
		}
	}

	glog.Infof("Partition counts: %v", partitionCountMap)
	return partitionCountMap
}

// IsHomogeneous reports whether all gpus share one partition configuration.
func IsHomogeneous(gpus map[string]map[string]interface{}) bool {
	partitionCountMap := UniquePartitionConfigCount(gpus)

	// Homogeneous if the map is empty or contains exactly one partition type
	return len(partitionCountMap) <= 1
}

const pciGPUGlob = "/module/amdgpu/drivers/pci:amdgpu/[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]:*"

func IsComputePartitionSupported() bool {
	return partitionSupported("available_compute_partition")
}

func IsMemoryPartitionSupported() bool {
	return partitionSupported("available_memory_partition")
}

// partitionSupported checks one GPU for the partition file; all GPUs on a
// node are the same model.
func partitionSupported(file string) bool {
	matches, _ := filepath.Glob("/sys" + pciGPUGlob)
	if len(matches) == 0 {
		return false
	}
	_, err := os.Stat(filepath.Join(matches[0], file))
	return err == nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// AMDGPU check if a particular card is an AMD GPU by checking the device's vendor ID
func AMDGPU(cardName string) bool {
	return isAMDGPU("/sys", cardName)
}

func isAMDGPU(sysRoot, cardName string) bool {
	device := filepath.Join(sysRoot, "class/drm", cardName, "device")
	// A partition is a platform device, which has no vendor file.
	if b, err := os.ReadFile(filepath.Join(device, "modalias")); err == nil && strings.HasPrefix(string(b), "platform:amdgpu_xcp") {
		return true
	}
	b, err := os.ReadFile(filepath.Join(device, "vendor"))
	if err != nil {
		glog.Errorf("Error reading the vendor of %s: %s", cardName, err)
		return false
	}
	return strings.TrimSpace(string(b)) == "0x1002" // AMD
}

func openAMDGPU(cardName string) (C.amdgpu_device_handle, error) {
	if !AMDGPU(cardName) {
		return nil, fmt.Errorf("%s is not an AMD GPU", cardName)
	}
	devPath := "/dev/dri/" + cardName

	dev, err := os.Open(devPath)

	if err != nil {
		return nil, fmt.Errorf("fail to open %s: %w", devPath, err)
	}
	// libdrm duplicates the fd, so it can be closed once initialized
	defer func() { _ = dev.Close() }()

	devFd := C.int(dev.Fd())

	var devHandle C.amdgpu_device_handle
	var major C.uint32_t
	var minor C.uint32_t

	rc := C.amdgpu_device_initialize(devFd, &major, &minor, &devHandle)

	if rc < 0 {
		return nil, fmt.Errorf("fail to initialize %s: %d", devPath, rc)
	}
	glog.Infof("Initialized AMD GPU version: major %d, minor %d", major, minor)

	return devHandle, nil

}

// DevFunctional does a simple check on whether a particular GPU is working
// by attempting to open the device
func DevFunctional(cardName string) bool {
	devHandle, err := openAMDGPU(cardName)
	if err != nil {
		glog.Errorf("%s", err)
		return false
	}
	defer C.amdgpu_device_deinitialize(devHandle)

	return true
}

// GetFirmwareVersions obtain a subset of firmware and feature version via libdrm
// amdgpu_query_firmware_version
func GetFirmwareVersions(cardName string) (map[string]uint32, map[string]uint32, error) {
	devHandle, err := openAMDGPU(cardName)
	if err != nil {
		return map[string]uint32{}, map[string]uint32{}, err
	}
	defer C.amdgpu_device_deinitialize(devHandle)

	featVersions, fwVersions := collectFirmware(func(fwType uint32) (uint32, uint32, error) {
		var ver, feat C.uint32_t
		if rc := C.amdgpu_query_firmware_version(devHandle, C.uint(fwType), 0, 0, &ver, &feat); rc < 0 {
			return 0, 0, fmt.Errorf("rc %d", rc)
		}
		return uint32(ver), uint32(feat), nil
	})
	return featVersions, fwVersions, nil
}

var firmwareTypes = []struct {
	name   string
	fwType uint32
}{
	{"VCE", C.AMDGPU_INFO_FW_VCE},
	{"UVD", C.AMDGPU_INFO_FW_UVD},
	{"MC", C.AMDGPU_INFO_FW_GMC},
	{"ME", C.AMDGPU_INFO_FW_GFX_ME},
	{"PFP", C.AMDGPU_INFO_FW_GFX_PFP},
	{"CE", C.AMDGPU_INFO_FW_GFX_CE},
	{"RLC", C.AMDGPU_INFO_FW_GFX_RLC},
	{"MEC", C.AMDGPU_INFO_FW_GFX_MEC},
	{"SMC", C.AMDGPU_INFO_FW_SMC},
	{"SDMA0", C.AMDGPU_INFO_FW_SDMA},
}

// collectFirmware queries every firmware type and leaves out the ones whose
// query fails, so no stale or zero version is reported for them.
func collectFirmware(query func(fwType uint32) (ver, feat uint32, err error)) (map[string]uint32, map[string]uint32) {
	featVersions := map[string]uint32{}
	fwVersions := map[string]uint32{}
	for _, t := range firmwareTypes {
		ver, feat, err := query(t.fwType)
		if err != nil {
			glog.Warningf("query %s firmware version: %v", t.name, err)
			continue
		}
		featVersions[t.name] = feat
		fwVersions[t.name] = ver
	}
	return featVersions, fwVersions
}

// ParseTopologyProperties parse for a property value in kfd topology file
// The format is usually one entry per line <name> <value>.  Examples in
// testdata/topology-parsing/.
func ParseTopologyProperties(path string, re *regexp.Regexp) (int64, error) {
	f, e := os.Open(path)
	if e != nil {
		return 0, e
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if m := re.FindStringSubmatch(scanner.Text()); m != nil {
			return strconv.ParseInt(m[1], 0, 64)
		}
	}
	if e = scanner.Err(); e != nil {
		return 0, e
	}
	return 0, errors.New("Topology property not found.  Regex: " + re.String())
}

// instinctNames names the Instinct parts by PCI device ID, from libdrm's
// amdgpu.ids. 0x74b9 is the MI325X virtual function, which libdrm does not list.
var instinctNames = map[int64]string{
	0x74a0: "AMD Instinct MI300A",
	0x74a1: "AMD Instinct MI300X",
	0x74a5: "AMD Instinct MI325X",
	0x74a9: "AMD Instinct MI300X HF",
	0x74b5: "AMD Instinct MI300X VF",
	0x74b6: "AMD Instinct MI308X",
	0x74b9: "AMD Instinct MI325X",
	0x74bd: "AMD Instinct MI300X HF",
}

// InstinctProductName returns the Instinct name for a PCI device ID when current
// is empty or generic. AMD SMI reports "AMD Radeon Graphics" for some Instinct
// cards (MI325X); otherwise it returns current.
func InstinctProductName(deviceID int64, current string) string {
	name, ok := instinctNames[deviceID]
	if !ok || (current != "" && !strings.Contains(current, "Radeon Graphics")) {
		return current
	}
	return name
}

// Newer kernels print an extra "program: N," field on the SMC line.
var fwVersionRe = regexp.MustCompile(`(\w+) feature version: (\d+),(?: program: \d+,)? firmware version: (0x[0-9a-fA-F]+)`)

func parseDebugFSFirmwareInfo(path string) (map[string]uint32, map[string]uint32) {
	feat := make(map[string]uint32)
	fw := make(map[string]uint32)

	glog.Info("Parsing " + path)
	f, e := os.Open(path)
	if e != nil {
		glog.Error("Fail to open " + path)
		return feat, fw
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if m := fwVersionRe.FindStringSubmatch(scanner.Text()); m != nil {
			v, _ := strconv.ParseUint(m[2], 0, 32)
			feat[m[1]] = uint32(v)
			v, _ = strconv.ParseUint(m[3], 0, 32)
			fw[m[1]] = uint32(v)
		}
	}
	return feat, fw
}

var topoDrmRenderMinorRe = regexp.MustCompile(`drm_render_minor\s(\d+)`)
var topoLocationIdRe = regexp.MustCompile(`location_id\s(\d+)`)
var topoDomainRe = regexp.MustCompile(`domain\s(\d+)`)
var topoUniqueIDRe = regexp.MustCompile(`unique_id\s(\d+)`)

// GetROCrUUIDsFromTopology returns the ROCr UUID for every KFD render node.
// ROCr represents the KFD unique_id as GPU-<16 lowercase hex digits>, which
// is the UUID spelling accepted by ROCR_VISIBLE_DEVICES on ROCm versions where
// the AMD SMI UUID has a different format.
func GetROCrUUIDsFromTopology(topoRootParam ...string) map[int]string {
	topoRoot := "/sys/class/kfd/kfd"
	if len(topoRootParam) == 1 {
		topoRoot = topoRootParam[0]
	}

	uuids := make(map[int]string)
	nodeFiles, _ := filepath.Glob(topoRoot + "/topology/nodes/*/properties")
	for _, nodeFile := range nodeFiles {
		renderMinor, err := ParseTopologyProperties(nodeFile, topoDrmRenderMinorRe)
		if err != nil || renderMinor <= 0 {
			continue
		}
		uniqueID, err := parseTopologyUniqueID(nodeFile)
		if err != nil {
			glog.Errorf("read ROCr UUID source from %s: %v", nodeFile, err)
			continue
		}
		if uniqueID == 0 {
			// APUs have no unique_id; the plugin names them by index.
			continue
		}
		uuids[int(renderMinor)] = fmt.Sprintf("GPU-%016x", uniqueID)
	}
	return uuids
}

// GetROCrIndexesFromTopology returns the ROCr agent index of every KFD GPU
// node with unique_id 0, which ROCr addresses by index instead of GPU-<unique_id>.
func GetROCrIndexesFromTopology(topoRootParam ...string) map[int]int {
	topoRoot := "/sys/class/kfd/kfd"
	if len(topoRootParam) == 1 {
		topoRoot = topoRootParam[0]
	}

	type nodeInfo struct {
		num      int
		renderD  int
		uniqueID uint64
	}
	var nodes []nodeInfo
	paths, err := filepath.Glob(topoRoot + "/topology/nodes/*/properties")
	if err != nil {
		glog.Errorf("glob KFD topology nodes: %v", err)
		return nil
	}
	for _, p := range paths {
		num, err := strconv.Atoi(filepath.Base(filepath.Dir(p)))
		if err != nil {
			continue
		}
		renderMinor, err := ParseTopologyProperties(p, topoDrmRenderMinorRe)
		if err != nil || renderMinor <= 0 {
			continue
		}
		uniqueID, err := parseTopologyUniqueID(p)
		if err != nil {
			continue
		}
		nodes = append(nodes, nodeInfo{num: num, renderD: int(renderMinor), uniqueID: uniqueID})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].num < nodes[j].num })

	indexes := make(map[int]int)
	for i, n := range nodes {
		if n.uniqueID == 0 {
			indexes[n.renderD] = i
		}
	}
	return indexes
}
func parseTopologyUniqueID(path string) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if match := topoUniqueIDRe.FindStringSubmatch(scanner.Text()); match != nil {
			return strconv.ParseUint(match[1], 10, 64)
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("unique_id not found")
}

func GetNodeIdsFromTopology(topoRootParam ...string) map[int]int {
	topoRoot := "/sys/class/kfd/kfd"
	if len(topoRootParam) == 1 {
		topoRoot = topoRootParam[0]
	}

	renderNodeIds := make(map[int]int)
	nodeFiles, _ := filepath.Glob(topoRoot + "/topology/nodes/*/properties")
	for _, nodeFile := range nodeFiles {
		glog.V(4).Info("Parsing " + nodeFile)
		v, e := ParseTopologyProperties(nodeFile, topoDrmRenderMinorRe)
		if e != nil {
			glog.Error(e)
			continue
		}

		if v <= 0 {
			continue
		}
		// For a certain drm_render_minor value in the properties file, we are assigning the nodeID as the <int> value from topology/nodes/<int>/properties/
		// Later we use the renderD of a certain GPU as the key to fetch its nodeID from here
		// Extract the node index (the folder name) from the file path
		nodeIndex := filepath.Base(filepath.Dir(nodeFile))

		// Convert the node index to an integer
		nodeId, err := strconv.Atoi(nodeIndex)
		if err != nil {
			glog.Errorf("Failed to convert node index %s to int: %v", nodeIndex, err)
			continue
		}

		renderNodeIds[int(v)] = nodeId
	}

	return renderNodeIds
}

func GetCardProductName(cardName string) (string, error) {
	devHandle, err := openAMDGPU(cardName)
	if err != nil {
		return "", err
	}
	defer C.amdgpu_device_deinitialize(devHandle)
	productNameStr := C.amdgpu_get_marketing_name(devHandle)
	if productNameStr == nil {
		return "", fmt.Errorf("failed to get product name for %s", cardName)
	}
	productName := C.GoString(productNameStr)
	return productName, nil
}
