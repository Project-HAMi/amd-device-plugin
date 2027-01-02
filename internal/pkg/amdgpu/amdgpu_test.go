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

package amdgpu

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func hasAMDGPU() bool {
	vendorFiles, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/vendor")
	for _, vendorFile := range vendorFiles {
		vendor, err := os.ReadFile(vendorFile)
		if err == nil && strings.TrimSpace(string(vendor)) == "0x1002" {
			return true
		}
	}
	return false
}

func TestFirmwareVersionConsistent(t *testing.T) {
	if !hasAMDGPU() {
		t.Skip("Skipping test, no AMD GPU found.")
	}

	devices := GetAMDGPUs()

	// a card without debugfs or without a usable DRM node is left out; the
	// others on the node are still compared
	compared := 0
	for pci, dev := range devices {
		card := fmt.Sprintf("card%d", dev["card"])
		t.Logf("%s, %s", pci, card)

		// debugfs path/interface may not be stable
		debugFSfeatVersion, debugFSfwVersion :=
			parseDebugFSFirmwareInfo("/sys/kernel/debug/dri/" + card[4:] + "/amdgpu_firmware_info")
		if len(debugFSfeatVersion) == 0 && len(debugFSfwVersion) == 0 {
			t.Logf("debugfs amdgpu_firmware_info unavailable for %s; not compared", card)
			continue
		}
		featVersion, fwVersion, err := GetFirmwareVersions(card)
		if err != nil {
			// Device exists but the DRM node is not usable (e.g. accel not
			// working on handheld/APU kernels); nothing to compare.
			t.Logf("DRM device %s not usable: %s; not compared", card, err.Error())
			continue
		}
		compared++

		for k := range featVersion {
			if featVersion[k] != debugFSfeatVersion[k] {
				t.Errorf("%s feature version not consistent: ioctl: %d, debugfs: %d",
					k, featVersion[k], debugFSfeatVersion[k])
			}
			if fwVersion[k] != debugFSfwVersion[k] {
				t.Errorf("%s firmware version not consistent: ioctl: %x, debugfs: %x",
					k, fwVersion[k], debugFSfwVersion[k])
			}
		}
	}
	if compared == 0 {
		t.Skip("no GPU with debugfs amdgpu_firmware_info and a usable DRM node; nothing to compare")
	}
}

func TestAMDGPUcountConsistent(t *testing.T) {
	if !hasAMDGPU() {
		t.Skip("Skipping test, no AMD GPU found.")
	}

	devices := GetAMDGPUs()

	matches, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/vendor")

	count := 0
	for _, vidPath := range matches {
		t.Log(vidPath)
		b, err := os.ReadFile(vidPath)
		vid := string(b)

		// AMD vendor ID is 0x1002
		if err == nil && strings.TrimSpace(vid) == "0x1002" {
			count++
		} else {
			t.Log(vid)
		}

	}

	if count != len(devices) {
		t.Errorf("AMD GPU counts differ: /sys/module/amdgpu: %d, /sys/class/drm: %d", len(devices), count)
	}

}

func TestDevFunctional(t *testing.T) {
	if !hasAMDGPU() {
		t.Skip("Skipping test, no AMD GPU found.")
	}

	devices := GetAMDGPUs()

	for _, dev := range devices {
		card := fmt.Sprintf("card%d", dev["card"])

		if !DevFunctional(card) {
			t.Errorf("%s: a discovered GPU must open", card)
		}
	}
}

func TestParseTopologyProperties(t *testing.T) {
	var v int64
	var e error
	var re *regexp.Regexp
	var path string

	re = regexp.MustCompile(`size_in_bytes\s(\d+)`)
	path = "../../../testdata/topology-parsing/topology/nodes/1/mem_banks/0/properties"
	v, _ = ParseTopologyProperties(path, re)
	if v != 17163091968 {
		t.Errorf("Error parsing %s for `%s`: expect %d", path, re.String(), 17163091968)
	}

	re = regexp.MustCompile(`flags\s(\d+)`)
	path = "../../../testdata/topology-parsing/topology/nodes/1/mem_banks/0/properties"
	v, _ = ParseTopologyProperties(path, re)
	if v != 0 {
		t.Errorf("Error parsing %s for `%s`: expect %d", path, re.String(), 0)
	}

	re = regexp.MustCompile(`simd_count\s(\d+)`)
	path = "../../../testdata/topology-parsing/topology/nodes/2/properties"
	v, _ = ParseTopologyProperties(path, re)
	if v != 256 {
		t.Errorf("Error parsing %s for `%s`: expect %d", path, re.String(), 256)
	}

	re = regexp.MustCompile(`simd_id_base\s(\d+)`)
	path = "../../../testdata/topology-parsing/topology/nodes/2/properties"
	v, _ = ParseTopologyProperties(path, re)
	if v != 2147487744 {
		t.Errorf("Error parsing %s for `%s`: expect %d", path, re.String(), 2147487744)
	}

	re = regexp.MustCompile(`asdf\s(\d+)`)
	path = "../../../testdata/topology-parsing/topology/nodes/2/properties"
	_, e = ParseTopologyProperties(path, re)
	if e == nil {
		t.Errorf("Error parsing %s for `%s`: expect error", path, re.String())
	}

}

func TestParseDebugFSFirmwareInfo(t *testing.T) {
	expFeat := map[string]uint32{
		"VCE":   0,
		"UVD":   0,
		"MC":    0,
		"ME":    35,
		"PFP":   35,
		"CE":    35,
		"RLC":   0,
		"MEC":   33,
		"MEC2":  33,
		"SOS":   0,
		"ASD":   0,
		"SMC":   0,
		"SDMA0": 40,
		"SDMA1": 40,
	}

	expFw := map[string]uint32{
		"VCE":   0x352d0400,
		"UVD":   0x01571100,
		"MC":    0x00000000,
		"ME":    0x00000094,
		"PFP":   0x000000a4,
		"CE":    0x0000004a,
		"RLC":   0x00000058,
		"MEC":   0x00000160,
		"MEC2":  0x00000160,
		"SOS":   0x00161a92,
		"ASD":   0x0016129a,
		"SMC":   0x001c2800,
		"SDMA0": 0x00000197,
		"SDMA1": 0x00000197,
	}

	feat, fw := parseDebugFSFirmwareInfo("../../../testdata/debugfs-parsing/amdgpu_firmware_info")

	for k := range expFeat {
		val, ok := feat[k]
		if !ok || val != expFeat[k] {
			t.Errorf("Error parsing feature version for %s: expect %d", k, expFeat[k])
		}
	}

	for k := range expFw {
		val, ok := fw[k]
		if !ok || val != expFw[k] {
			t.Errorf("Error parsing firmware version for %s: expect %#08x", k, expFw[k])
		}
	}
	if len(feat) != len(expFeat) || len(fw) != len(expFw) {
		t.Errorf("Incorrect parsing of amdgpu firmware info from debugfs")
	}
}

// Kernel 7.0 on an MI325X prints "program: N," between the SMC feature and
// firmware versions; the SMC entry must still parse.
func TestParseDebugFSFirmwareInfoSMCProgram(t *testing.T) {
	feat, fw := parseDebugFSFirmwareInfo("../../../testdata/debugfs-parsing/amdgpu_firmware_info_mi325x")
	if v, ok := fw["SMC"]; !ok || v != 0x07551300 {
		t.Errorf("SMC firmware = %#x (present %v), want 0x07551300", v, ok)
	}
	if v, ok := feat["SMC"]; !ok || v != 0 {
		t.Errorf("SMC feature = %d (present %v), want 0", v, ok)
	}
	if v := fw["MEC"]; v != 0x000080c2 {
		t.Errorf("MEC firmware = %#x, want 0x80c2 (a line without program must still parse)", v)
	}
}

func TestUniquePartitionConfigCountSkipsFixedPartitions(t *testing.T) {
	gpus := map[string]map[string]interface{}{
		"vf":   {"computePartitionType": "spx", "memoryPartitionType": "nps1", "computePartitionFixed": true},
		"real": {"computePartitionType": "qpx", "memoryPartitionType": "nps1"},
	}
	got := UniquePartitionConfigCount(gpus)
	if len(got) != 1 || got["qpx_nps1"] != 1 {
		t.Fatalf("counts = %v, want only qpx_nps1 (a VF cannot change its partition)", got)
	}
}

func TestRenderDevIdsFromTopology(t *testing.T) {
	renderDevIds := GetDevIdsFromTopology("../../../testdata/topology-parsing-mi308")

	expDevIds := map[int]string{
		128: "0000:0a:00:0",
		129: "0000:0a:00:0",
		130: "0000:0a:00:0",
		131: "0000:0a:00:0",
		136: "0000:80:00:0",
		137: "0000:80:00:0",
		138: "0000:80:00:0",
		139: "0000:80:00:0",
		144: "0000:a4:00:0",
		145: "0000:a4:00:0",
		146: "0000:a4:00:0",
		147: "0000:a4:00:0",
		152: "0000:c8:00:0",
		153: "0000:c8:00:0",
		154: "0000:c8:00:0",
		155: "0000:c8:00:0",
		160: "0001:0b:00:0",
		161: "0001:0b:00:0",
		162: "0001:0b:00:0",
		163: "0001:0b:00:0",
		168: "0001:81:00:0",
		169: "0001:81:00:0",
		170: "0001:81:00:0",
		171: "0001:81:00:0",
		176: "0001:a5:00:0",
		177: "0001:a5:00:0",
		178: "0001:a5:00:0",
		179: "0001:a5:00:0",
		184: "0001:c9:00:0",
		185: "0001:c9:00:0",
		186: "0001:c9:00:0",
		187: "0001:c9:00:0"}
	if !reflect.DeepEqual(renderDevIds, expDevIds) {
		val, _ := json.MarshalIndent(renderDevIds, "", "  ")
		exp, _ := json.MarshalIndent(expDevIds, "", "  ")

		t.Errorf("RenderNode set was incorrect")
		t.Errorf("Got: %s", val)
		t.Errorf("Want: %s", exp)
	}
}

func TestROCrUUIDsFromTopology(t *testing.T) {
	got := GetROCrUUIDsFromTopology("../../../testdata/topology-parsing")
	want := map[int]string{
		128: "GPU-c34ec50444dd0a6c",
		129: "GPU-c34ec50444dd0a6d",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ROCr UUIDs = %#v, want %#v", got, want)
	}
}

func TestReadPartition(t *testing.T) {
	dir := t.TempDir()

	// RDNA has no partition files, which must not be reported as an error
	if got, err := readPartition(filepath.Join(dir, "current_compute_partition")); got != "" || err != nil {
		t.Errorf("missing file: got (%q, %v), want (\"\", nil)", got, err)
	}

	f := filepath.Join(dir, "current_memory_partition")
	if err := os.WriteFile(f, []byte("NPS1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readPartition(f); got != "nps1" || err != nil {
		t.Errorf("existing file: got (%q, %v), want (\"nps1\", nil)", got, err)
	}

	// a real read error (directory) is still reported
	if _, err := readPartition(dir); err == nil {
		t.Error("directory: want an error")
	}
}

func TestFamilyIDtoStringRDNA4(t *testing.T) {
	if got, err := FamilyIDtoString(152); err != nil || got != "GC_12_0_0" {
		t.Errorf("FamilyIDtoString(152) = %q, %v; want GC_12_0_0", got, err)
	}
}

func writeTopologyProperties(t *testing.T, root string, node int, renderMinor, uniqueID uint64) {
	t.Helper()
	dir := filepath.Join(root, "topology", "nodes", fmt.Sprintf("%d", node))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("simd_count 24\ndrm_render_minor %d\nunique_id %d\n", renderMinor, uniqueID)
	if err := os.WriteFile(filepath.Join(dir, "properties"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mi355xSysfs is the captured sysfs tree of an 8x MI355X node in SPX/NPS1 on
// kernel 6.8.0-136 (testdata/sysfs-mi355x-spx/README.md).
const mi355xSysfs = "../../../testdata/sysfs-mi355x-spx/sys"
const mi355xKFD = mi355xSysfs + "/class/kfd/kfd"

func TestGetAMDGPUsFromFixture(t *testing.T) {
	devices := GetAMDGPUs(mi355xSysfs)

	want := map[string]struct {
		card, renderD, nodeId, numaNode int
		devID                           string
	}{
		"0000:75:00.0": {card: 1, renderD: 128, nodeId: 8, numaNode: 0, devID: "0000:75:00:0"},
		"0000:05:00.0": {card: 9, renderD: 136, nodeId: 9, numaNode: 1, devID: "0000:05:00:0"},
		"0000:65:00.0": {card: 17, renderD: 144, nodeId: 10, numaNode: 3, devID: "0000:65:00:0"},
		"0000:15:00.0": {card: 25, renderD: 152, nodeId: 11, numaNode: 2, devID: "0000:15:00:0"},
		"0000:f5:00.0": {card: 33, renderD: 160, nodeId: 12, numaNode: 4, devID: "0000:f5:00:0"},
		"0000:85:00.0": {card: 41, renderD: 168, nodeId: 13, numaNode: 5, devID: "0000:85:00:0"},
		"0000:e5:00.0": {card: 49, renderD: 176, nodeId: 14, numaNode: 7, devID: "0000:e5:00:0"},
		"0000:95:00.0": {card: 57, renderD: 184, nodeId: 15, numaNode: 6, devID: "0000:95:00:0"},
	}
	if len(devices) != len(want) {
		t.Fatalf("GetAMDGPUs returned %d devices, want %d: %v", len(devices), len(want), devices)
	}
	for bdf, exp := range want {
		dev, ok := devices[bdf]
		if !ok {
			t.Errorf("missing device %s", bdf)
			continue
		}
		if dev["card"] != exp.card || dev["renderD"] != exp.renderD || dev["nodeId"] != exp.nodeId || dev["numaNode"] != exp.numaNode {
			t.Errorf("%s: got card=%v renderD=%v nodeId=%v numaNode=%v, want card=%d renderD=%d nodeId=%d numaNode=%d",
				bdf, dev["card"], dev["renderD"], dev["nodeId"], dev["numaNode"], exp.card, exp.renderD, exp.nodeId, exp.numaNode)
		}
		if dev["devID"] != exp.devID {
			t.Errorf("%s: devID=%v, want %s", bdf, dev["devID"], exp.devID)
		}
		if dev["computePartitionType"] != "spx" || dev["memoryPartitionType"] != "nps1" {
			t.Errorf("%s: partition=%v/%v, want spx/nps1", bdf, dev["computePartitionType"], dev["memoryPartitionType"])
		}
	}
	for key := range devices {
		if strings.HasPrefix(key, "amdgpu_xcp_") {
			t.Errorf("unexpected XCP entry %s: this kernel does not publish XCP render minors in KFD topology", key)
		}
	}
}

func TestGetDevIdsFromTopologyMI355X(t *testing.T) {
	got := GetDevIdsFromTopology(mi355xKFD)
	want := map[int]string{
		128: "0000:75:00:0", 136: "0000:05:00:0", 144: "0000:65:00:0", 152: "0000:15:00:0",
		160: "0000:f5:00:0", 168: "0000:85:00:0", 176: "0000:e5:00:0", 184: "0000:95:00:0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("renderDevIds = %#v, want %#v", got, want)
	}
}

func TestGetROCrUUIDsFromTopologyMI355X(t *testing.T) {
	got := GetROCrUUIDsFromTopology(mi355xKFD)
	want := map[int]string{
		128: "GPU-08da82c12ef81b5d",
		136: "GPU-c62ac130ee448403",
		144: "GPU-8aa2810481bf6315",
		152: "GPU-f32cb37ceef6feb5",
		160: "GPU-e88fa10fb8782ebc",
		168: "GPU-cf10e0d8795d487e",
		176: "GPU-6402daab8ae76e4e",
		184: "GPU-1303b4d1d1d0c537",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ROCr UUIDs = %#v, want %#v", got, want)
	}
}

func TestGetROCrIndexesFromTopology(t *testing.T) {
	root := t.TempDir()
	// node 0 is the CPU (no renderD), node 1 is an APU with unique_id 0,
	// node 2 is a discrete GPU with a real unique_id.
	writeTopologyProperties(t, root, 0, 0, 0)
	writeTopologyProperties(t, root, 1, 128, 0)
	writeTopologyProperties(t, root, 2, 129, 5)

	got := GetROCrIndexesFromTopology(root)
	if idx, ok := got[128]; !ok || idx != 0 {
		t.Errorf("index for renderD128 = %d, %v; want 0, true", idx, ok)
	}
	if _, ok := got[129]; ok {
		t.Error("renderD129 has a real unique_id and must not get an index fallback")
	}
}

func TestPartitionCapacity(t *testing.T) {
	// MI355X whole-GPU values: 294896 MB VRAM (amdsmi-static fixture) and
	// 304 CUs (8 XCCs x 38).
	whole := DeviceCapacity{VRAMMiB: 287984, CUCount: 304}

	tests := []struct {
		name        string
		partitions  int
		wantVRAMMiB int32
		wantCUCount int32
	}{
		{"SPX", 1, 287984, 304},
		{"DPX", 2, 143992, 152},
		{"QPX", 4, 71996, 76},
		{"CPX", 8, 35998, 38},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PartitionCapacity(whole, tt.partitions)
			if got.VRAMMiB != tt.wantVRAMMiB || got.CUCount != tt.wantCUCount {
				t.Errorf("PartitionCapacity(%d) = %d MiB, %d CUs; want %d MiB, %d CUs",
					tt.partitions, got.VRAMMiB, got.CUCount, tt.wantVRAMMiB, tt.wantCUCount)
			}
		})
	}
}

func TestDiscoverGPUsResetsPerGPU(t *testing.T) {
	root := t.TempDir()
	mk := func(dir string, files ...string) {
		t.Helper()
		for _, f := range files {
			p := filepath.Join(root, dir, f)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	pci := "module/amdgpu/drivers/pci:amdgpu/"
	mk(pci+"0000:03:00.0", "numa_node", "current_compute_partition", "current_memory_partition", "drm/card0/x", "drm/renderD128/x", "drm/ttm/x")
	mk(pci+"0000:83:00.0", "numa_node", "drm/card1/x") // no render node
	mk(pci+"0000:c3:00.0", "numa_node", "drm/card2/x", "drm/renderD130/x")
	mk("devices/platform/amdgpu_xcp_1", "x") // partition without drm entries
	mk("devices/platform/amdgpu_xcp_2", "drm/renderD129/x")

	devs := discoverGPUs(root,
		map[int]string{128: "0000:03:00:0", 129: "0000:03:00:0"},
		map[int]int{128: 1, 129: 2})

	if len(devs) != 3 {
		t.Fatalf("got %d devices, want 3: %v", len(devs), devs)
	}
	if _, ok := devs["0000:83:00.0"]; ok {
		t.Error("GPU without render node must be skipped")
	}
	if d := devs["0000:c3:00.0"]; d["devID"] != "" || d["nodeId"] != 0 || d["card"] != 2 || d["renderD"] != 130 {
		t.Errorf("GPU without KFD node inherited values: %v", d)
	}
	if d := devs["amdgpu_xcp_2"]; d["devID"] != "0000:03:00:0" || d["nodeId"] != 2 || d["card"] != 0 {
		t.Errorf("partition: %v", d)
	}

	// The partitions of a GPU without a NUMA node stay
	if err := os.WriteFile(filepath.Join(root, pci, "0000:03:00.0", "numa_node"), []byte("-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	devs = discoverGPUs(root, map[int]string{128: "0000:03:00:0", 129: "0000:03:00:0"}, map[int]int{128: 1, 129: 2})
	if d := devs["amdgpu_xcp_2"]; d == nil || d["numaNode"] != -1 {
		t.Errorf("partition of a GPU without a NUMA node: %v", d)
	}
}

// A partition is a platform device without a vendor file.
func TestIsAMDGPU(t *testing.T) {
	root := t.TempDir()
	for card, file := range map[string][2]string{
		"card0": {"vendor", "0x1002\n"},
		"card1": {"modalias", "platform:amdgpu_xcp_1\n"},
		"card2": {"vendor", "0x10de\n"},
		"card3": {"modalias", "platform:simple-framebuffer\n"},
	} {
		dir := filepath.Join(root, "class/drm", card, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file[0]), []byte(file[1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for card, want := range map[string]bool{"card0": true, "card1": true, "card2": false, "card3": false, "card4": false} {
		if got := isAMDGPU(root, card); got != want {
			t.Errorf("isAMDGPU(%s) = %v, want %v", card, got, want)
		}
	}
}

func TestNewDeviceCapacityRejectsZeroCUs(t *testing.T) {
	if _, err := newDeviceCapacity("card0", 16<<30, 0); err == nil {
		t.Error("0 CUs: want an error")
	}
	if c, err := newDeviceCapacity("card0", 16<<30, 32); err != nil || c != (DeviceCapacity{VRAMMiB: 16384, CUCount: 32}) {
		t.Errorf("got %v, %v", c, err)
	}
}

func TestCollectFirmwareSkipsFailedQueries(t *testing.T) {
	feat, fw := collectFirmware(func(fwType uint32) (uint32, uint32, error) {
		if fwType == firmwareTypes[1].fwType {
			return 0, 0, fmt.Errorf("rc -22")
		}
		return fwType + 100, fwType, nil
	})
	if _, ok := fw["UVD"]; ok {
		t.Errorf("failed UVD query reported: %v", fw)
	}
	if _, ok := feat["UVD"]; ok {
		t.Errorf("failed UVD query reported: %v", feat)
	}
	if len(fw) != len(firmwareTypes)-1 || fw["ME"] != firmwareTypes[3].fwType+100 || feat["ME"] != firmwareTypes[3].fwType {
		t.Errorf("fw %v feat %v", fw, feat)
	}
}

func TestParseTopologyPropertiesReportsScanError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "properties")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 1<<17)+"\nsimd_count 4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseTopologyProperties(path, regexp.MustCompile(`simd_count\s(\d+)`)); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("err = %v, want bufio.ErrTooLong", err)
	}
}

func TestParseDebugFSFirmwareInfoFullUint32(t *testing.T) {
	path := filepath.Join(t.TempDir(), "amdgpu_firmware_info")
	if err := os.WriteFile(path, []byte("SOS feature version: 4294967295, firmware version: 0x80000001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	feat, fw := parseDebugFSFirmwareInfo(path)
	if feat["SOS"] != 0xffffffff || fw["SOS"] != 0x80000001 {
		t.Errorf("feat %#x fw %#x", feat["SOS"], fw["SOS"])
	}
}

// The newer families must resolve by their kernel UAPI ids even when the
// libdrm headers the image builds against predate them.
func TestFamilyIDtoStringUsesKernelIDs(t *testing.T) {
	for id, want := range map[uint32]string{
		145: "GC_11_0_0", 146: "YC", 148: "GC_11_0_1", 149: "GC_10_3_6",
		150: "GC_11_5_0", 151: "GC_10_3_7", 152: "GC_12_0_0",
	} {
		if got, err := FamilyIDtoString(id); err != nil || got != want {
			t.Errorf("FamilyIDtoString(%d) = %q, %v, want %q", id, got, err, want)
		}
	}
}

// IsHomogeneous judges the GPUs it is given instead of rescanning the node.
func TestIsHomogeneousUsesGivenGPUs(t *testing.T) {
	gpu := func(c, m string) map[string]interface{} {
		return map[string]interface{}{"computePartitionType": c, "memoryPartitionType": m}
	}
	for name, tc := range map[string]struct {
		gpus map[string]map[string]interface{}
		want bool
	}{
		"rdna":  {map[string]map[string]interface{}{"a": gpu("", ""), "b": gpu("", "")}, true},
		"same":  {map[string]map[string]interface{}{"a": gpu("spx", "nps1"), "b": gpu("spx", "nps1")}, true},
		"mixed": {map[string]map[string]interface{}{"a": gpu("spx", "nps1"), "b": gpu("cpx", "nps1")}, false},
	} {
		if got := IsHomogeneous(tc.gpus); got != tc.want {
			t.Errorf("%s: IsHomogeneous = %v, want %v", name, got, tc.want)
		}
	}
}

func TestWithoutExcluded(t *testing.T) {
	gpus := map[string]map[string]interface{}{
		"0000:06:00.0": {"card": 1},
		"0000:0A:00.0": {"card": 2},
		"0000:0e:00.0": {"card": 3},
	}
	SetExcluded([]string{" 0000:0a:00.0 ", "CARD3", "", "card9"})
	t.Cleanup(func() { SetExcluded(nil) })
	got := withoutExcluded(gpus, excluded)
	if len(got) != 1 || got["0000:06:00.0"] == nil {
		t.Fatalf("kept %v, want only 0000:06:00.0 (BDF match is case-insensitive, card names too)", got)
	}
	if len(gpus) != 3 {
		t.Fatal("the input map was modified")
	}
	SetExcluded(nil)
	if got := withoutExcluded(gpus, excluded); len(got) != 3 {
		t.Fatalf("nothing excluded kept %d GPUs, want 3", len(got))
	}
}

// Excluding a partitioned GPU leaves none of its partitions behind.
func TestWithoutExcludedPartitions(t *testing.T) {
	gpus := map[string]map[string]interface{}{
		"0000:06:00.0": {"card": 1, "devID": "0000:06:00:0"},
		"amdgpu_xcp_0": {"card": 2, "devID": "0000:06:00:0"},
		"0000:0a:00.0": {"card": 3, "devID": "0000:0a:00:0"},
		"amdgpu_xcp_1": {"card": 4, "devID": "0000:0a:00:0"},
	}
	for id, want := range map[string]int{"0000:06:00.0": 2, "card1": 2, "card2": 3} {
		got := withoutExcluded(gpus, []string{id})
		if len(got) != want || got["amdgpu_xcp_0"] != nil || got["amdgpu_xcp_1"] == nil {
			t.Errorf("excluding %s kept %v, want %d entries", id, got, want)
		}
	}
}

// A GPU with current_compute_partition but no available_compute_partition is
// an SR-IOV VF: it reports a type it cannot change.
func TestComputePartitionFixedForVF(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(mi355xSysfs)); err != nil {
		t.Fatal(err)
	}
	gpus := filepath.Join(root, "module/amdgpu/drivers/pci:amdgpu")
	if err := os.Remove(filepath.Join(gpus, "0000:75:00.0/available_compute_partition")); err != nil {
		t.Fatal(err)
	}
	for key, dev := range GetAMDGPUs(root) {
		if want := key == "0000:75:00.0"; dev["computePartitionFixed"] != want {
			t.Errorf("%s: computePartitionFixed = %v, want %v", key, dev["computePartitionFixed"], want)
		}
	}
}

func TestInstinctProductName(t *testing.T) {
	cases := []struct {
		id      int64
		current string
		want    string
	}{
		{0x74b9, "AMD Radeon Graphics", "AMD Instinct MI325X"},
		{0x74b9, "", "AMD Instinct MI325X"},
		{0x74a1, "AMD Instinct MI300X", "AMD Instinct MI300X"},
		{0x74a1, "Custom Name", "Custom Name"},
		{0x1002, "AMD Radeon Graphics", "AMD Radeon Graphics"},
	}
	for _, c := range cases {
		if got := InstinctProductName(c.id, c.current); got != c.want {
			t.Errorf("InstinctProductName(%#x, %q) = %q, want %q", c.id, c.current, got, c.want)
		}
	}
}

func TestAddDXG(t *testing.T) {
	const native = "0000:06:00.0"
	gpus := map[string]map[string]interface{}{native: {"card": 0, "renderD": 128, "devID": native}}
	addDXG(gpus, DXGInfo{DeviceCapacity: DeviceCapacity{CUCount: 8, VRAMMiB: 1024}})
	if len(gpus) != 2 || gpus[DXGBDF]["card"] != 1 || gpus[DXGBDF]["renderD"] != 129 || gpus[DXGBDF]["dxg"].(DXGInfo).VRAMMiB != 1024 {
		t.Fatal(gpus)
	}
	if kept := withoutExcluded(gpus, []string{"card0"}); len(kept) != 1 || kept[DXGBDF] == nil {
		t.Fatal(kept)
	}
	if kept := withoutExcluded(gpus, []string{DXGBDF}); len(kept) != 1 || kept[native] == nil {
		t.Fatal(kept)
	}
}
