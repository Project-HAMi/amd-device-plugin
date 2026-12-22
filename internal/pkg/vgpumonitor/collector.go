/*
Copyright 2026 The HAMi Authors.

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

package vgpumonitor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/utils"
)

const (
	// DefaultCgroupRoot and DefaultDRMRoot are where a node mounts them.
	DefaultCgroupRoot = "/sys/fs/cgroup"
	DefaultDRMRoot    = "/sys/class/drm"

	// registerAnnosKey is the node annotation the device plugin publishes its cards in.
	registerAnnosKey = "hami.io/node-amd-register"

	resourcePrefix = "amd.com/"
	memoryResource = "amd.com/gpumem"
	mib            = 1 << 20
)

// The metric names and labels match the NVIDIA vGPUmonitor, so dashboards that
// chart one vendor chart the other.
var (
	collectSuccessDesc = prometheus.NewDesc("hami_vgpumonitor_collect_success",
		"Whether the last metrics collection fully succeeded (1) or any part of it failed (0)",
		[]string{"node"}, nil)

	hostLabels         = []string{"node", "device_index", "device_uuid", "device_type"}
	hostMemoryUsedDesc = prometheus.NewDesc("hami_host_gpu_memory_used_bytes", "GPU device memory usage in bytes", hostLabels, nil)
	// The NVIDIA monitor has no total, its dashboards read it from DCGM; AMD has no other source.
	hostMemoryTotalDesc = prometheus.NewDesc("hami_host_gpu_memory_total_bytes", "GPU device memory capacity in bytes", hostLabels, nil)
	hostUtilDesc        = prometheus.NewDesc("hami_host_gpu_utilization_ratio", "GPU core utilization ratio (0-100)", hostLabels, nil)
	hostTempDesc        = prometheus.NewDesc("hami_host_gpu_temperature_celsius", "GPU temperature in degrees Celsius (edge, or junction on Instinct cards)", hostLabels, nil)
	hostPowerDesc       = prometheus.NewDesc("hami_host_gpu_power_usage_watts", "GPU power draw in watts", hostLabels, nil)

	ctrLabels         = []string{"namespace", "pod", "container", "vdevice_index", "device_uuid"}
	ctrMemoryUsedDesc = prometheus.NewDesc("hami_vgpu_memory_used_bytes", "vGPU device memory usage in bytes", ctrLabels, nil)
	ctrMemoryLimitDsc = prometheus.NewDesc("hami_vgpu_memory_limit_bytes", "vGPU device memory limit in bytes", ctrLabels, nil)
)

// Collector reports AMD GPU metrics of one node. Device memory, load,
// temperature and power come from sysfs, and the per-container memory comes
// from the dmem cgroup controller, so it needs no ROCm tooling in its image.
type Collector struct {
	NodeName   string
	CgroupRoot string
	DRMRoot    string
	// Pods lists the pods on this node and Node returns this node, whose
	// registration annotation names the devices by UUID.
	Pods func() ([]*corev1.Pod, error)
	Node func() (*corev1.Node, error)
}

var _ prometheus.Collector = (*Collector)(nil)

func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{collectSuccessDesc, hostMemoryUsedDesc, hostMemoryTotalDesc, hostUtilDesc, hostTempDesc, hostPowerDesc, ctrMemoryUsedDesc, ctrMemoryLimitDsc} {
		ch <- d
	}
}

func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	success := 1.0
	devices, err := c.registeredDevices()
	if err != nil {
		// Without the registration neither host nor container metrics can be named.
		glog.Errorf("Failed to read the registered AMD devices: %v", err)
		success = 0
	} else {
		if err := c.collectHost(ch, devices); err != nil {
			glog.Errorf("Failed to collect AMD host metrics: %v", err)
			success = 0
		}
		if err := c.collectContainers(ch, devices); err != nil {
			glog.Errorf("Failed to collect AMD container metrics: %v", err)
			success = 0
		}
	}
	ch <- prometheus.MustNewConstMetric(collectSuccessDesc, prometheus.GaugeValue, success, c.NodeName)
}

// registeredDevices maps a PCI address to the devices the plugin registered
// there: the GPU, or each of its partitions.
func (c *Collector) registeredDevices() (map[string][]*utils.DeviceInfo, error) {
	node, err := c.Node()
	if err != nil {
		return nil, err
	}
	raw, ok := node.Annotations[registerAnnosKey]
	if !ok {
		return nil, fmt.Errorf("node %s has no %s annotation", node.Name, registerAnnosKey)
	}
	var infos []*utils.DeviceInfo
	if err := json.Unmarshal([]byte(raw), &infos); err != nil {
		return nil, fmt.Errorf("decode %s: %w", registerAnnosKey, err)
	}
	byBDF := make(map[string][]*utils.DeviceInfo, len(infos))
	for _, info := range infos {
		if bdf, ok := info.CustomInfo["pciBDF"].(string); ok {
			byBDF[bdf] = append(byBDF[bdf], info)
		}
	}
	return byBDF, nil
}

func (c *Collector) collectHost(ch chan<- prometheus.Metric, devices map[string][]*utils.DeviceInfo) error {
	cards, err := filepath.Glob(filepath.Join(c.DRMRoot, "card*", "device"))
	if err != nil {
		return err
	}
	var failed []string
	for _, dir := range cards {
		uevent, err := os.ReadFile(filepath.Join(dir, "uevent"))
		if err != nil || !strings.Contains(string(uevent), "DRIVER=amdgpu") {
			continue
		}
		bdf := ueventValue(string(uevent), "PCI_SLOT_NAME")
		infos := devices[bdf]
		if len(infos) == 0 {
			// An unregistered card, such as an iGPU the plugin does not share.
			continue
		}
		info := infos[0]
		labels := []string{c.NodeName, strconv.Itoa(int(info.Index)), info.ID, info.Type}
		emit := func(desc *prometheus.Desc, file string, scale float64, optional bool) {
			v, err := readNumber(filepath.Join(dir, file))
			if err != nil {
				if optional && os.IsNotExist(err) {
					return
				}
				failed = append(failed, fmt.Sprintf("%s %s: %v", bdf, file, err))
				return
			}
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v*scale, append([]string{}, labels...)...)
		}
		emit(hostMemoryUsedDesc, "mem_info_vram_used", 1, false)
		emit(hostMemoryTotalDesc, "mem_info_vram_total", 1, false)
		emit(hostUtilDesc, "gpu_busy_percent", 1, false)
		// hwmon reports millidegrees and microwatts, and a card may lack either sensor.
		// Instinct cards omit edge temp1_input and power1_average, exposing junction
		// temp2_input and power1_input instead.
		if hw, _ := filepath.Glob(filepath.Join(dir, "hwmon", "hwmon*")); len(hw) > 0 {
			pick := func(names ...string) string {
				for _, name := range names {
					p := filepath.Join(hw[0], name)
					if _, err := os.Stat(p); !os.IsNotExist(err) {
						r, _ := filepath.Rel(dir, p)
						return r
					}
				}
				return ""
			}
			if f := pick("temp1_input", "temp2_input"); f != "" {
				emit(hostTempDesc, f, 1e-3, true)
			}
			if f := pick("power1_average", "power1_input"); f != "" {
				emit(hostPowerDesc, f, 1e-6, true)
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("unreadable sysfs files: %s", strings.Join(failed, "; "))
	}
	return nil
}

func (c *Collector) collectContainers(ch chan<- prometheus.Metric, devices map[string][]*utils.DeviceInfo) error {
	pods, err := c.Pods()
	if err != nil {
		return err
	}
	usages, err := ReadContainerVRAM(c.CgroupRoot)
	if err != nil {
		return err
	}
	type owner struct {
		pod        *corev1.Pod
		container  corev1.Container
		allocation utils.ContainerDevices
	}
	owners := map[string]owner{}
	for _, pod := range pods {
		var allocated utils.PodSingleDevice
		if pod.Annotations[utils.DeviceAllocation] != "" {
			podDevices, err := utils.DecodePodDevices(map[string]string{"amd": utils.DeviceAllocation}, pod.Annotations)
			if err != nil {
				glog.Warningf("Failed to decode AMD allocations for pod %s/%s: %v", pod.Namespace, pod.Name, err)
			}
			allocated = podDevices["amd"]
		}
		containers := append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
		statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for _, st := range statuses {
			_, id, ok := strings.Cut(st.ContainerID, "://")
			if !ok {
				continue
			}
			for i, ctr := range containers {
				if ctr.Name == st.Name && requestsAMD(ctr) {
					var allocation utils.ContainerDevices
					if i < len(allocated) {
						allocation = allocated[i]
					}
					owners[id] = owner{pod, ctr, allocation}
				}
			}
		}
	}

	// A container holding several cards numbers them in region order.
	sort.Slice(usages, func(i, j int) bool { return usages[i].Region < usages[j].Region })
	next := map[string]int{}
	var unknown []string
	for _, u := range usages {
		o, ok := owners[u.ContainerID]
		if !ok {
			continue
		}
		// Only "drm/<pci address>/<region>" names a card. Anything else belongs to
		// another controller user and is not this monitor's to report.
		parts := strings.Split(u.Region, "/")
		if len(parts) < 3 || parts[0] != "drm" {
			continue
		}
		bdf := parts[1]
		infos := devices[bdf]
		// The kernel lists every GPU of the node in every cgroup. Unused, it is
		// worth a series only when the container was given it.
		if u.Used == 0 && !holdsAny(o.allocation, infos) {
			continue
		}
		if len(infos) == 0 {
			unknown = append(unknown, bdf)
			continue
		}
		// The partitions of a GPU share its region: name the one the container
		// holds and add up the memory when it holds several.
		info := infos[0]
		var allocated float64
		for _, d := range o.allocation {
			i := slices.IndexFunc(infos, func(i *utils.DeviceInfo) bool { return i.ID == d.UUID })
			if i < 0 {
				continue
			}
			if allocated == 0 {
				info = infos[i]
			}
			allocated += float64(d.Usedmem) * mib
		}
		idx := next[u.ContainerID]
		next[u.ContainerID]++
		labels := []string{o.pod.Namespace, o.pod.Name, o.container.Name, strconv.Itoa(idx), info.ID}
		ch <- prometheus.MustNewConstMetric(ctrMemoryUsedDesc, prometheus.GaugeValue, float64(u.Used), labels...)
		// Prefer a container's dmem cap. The plugin caps the parent pod cgroup,
		// so an uncapped container falls back to its scheduler allocation, not
		// the shared pod cap. Allocation slots list init containers first.
		limit := float64(u.Limit)
		if limit == 0 {
			limit = allocated
		}
		// Preserve the explicit-MiB fallback for pods without a matching allocation.
		if limit == 0 {
			if q, ok := o.container.Resources.Limits[memoryResource]; ok {
				limit = float64(q.Value() * mib)
			}
		}
		if limit > 0 {
			ch <- prometheus.MustNewConstMetric(ctrMemoryLimitDsc, prometheus.GaugeValue, limit, labels...)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("containers hold memory on unregistered devices: %s", strings.Join(unknown, ", "))
	}
	return nil
}

// holdsAny reports whether allocation includes one of infos. Without an
// allocation, as for a pod HAMi did not schedule, any registered GPU may be it.
func holdsAny(allocation utils.ContainerDevices, infos []*utils.DeviceInfo) bool {
	if len(allocation) == 0 {
		return len(infos) > 0
	}
	return slices.ContainsFunc(infos, func(i *utils.DeviceInfo) bool {
		return slices.ContainsFunc(allocation, func(d utils.ContainerDevice) bool { return d.UUID == i.ID })
	})
}

// requestsAMD reports whether the container asks for any amd.com resource, which
// is how a container using a card is told from the rest of the node's pods.
func requestsAMD(ctr corev1.Container) bool {
	for name := range ctr.Resources.Limits {
		if strings.HasPrefix(string(name), resourcePrefix) {
			return true
		}
	}
	return false
}

func ueventValue(uevent, key string) string {
	for line := range strings.SplitSeq(uevent, "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func readNumber(path string) (float64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
}
