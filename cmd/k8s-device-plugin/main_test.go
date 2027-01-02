package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// The driver can load, or finish setting up its GPUs, after the plugin started.
func TestWaitForMoreGPUs(t *testing.T) {
	sysfs := t.TempDir()
	addGPU := func(node string) {
		if err := os.MkdirAll(filepath.Join(sysfs, "module/amdgpu/drivers/pci:amdgpu", node), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for known, node := range []string{"0000:05:00.0/drm/renderD128", "0000:26:00.0/drm/renderD136"} {
		if got := countGPUs(sysfs); got != known {
			t.Fatalf("countGPUs = %d, want %d", got, known)
		}
		done := make(chan struct{})
		go func() {
			waitForMoreGPUs(sysfs, known, time.Millisecond)
			close(done)
		}()
		select {
		case <-done:
			t.Fatalf("returned with the %d GPUs already known", known)
		case <-time.After(20 * time.Millisecond):
		}
		addGPU(node)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("GPU %s was not noticed", node)
		}
	}
}

func TestResourceNames(t *testing.T) {
	gpu := func(compute, memory string) map[string]interface{} {
		return map[string]interface{}{"computePartitionType": compute, "memoryPartitionType": memory}
	}
	rdna := map[string]map[string]interface{}{"a": gpu("", "")}
	spx := map[string]map[string]interface{}{"a": gpu("spx", "nps1"), "b": gpu("spx", "nps1")}
	// one busy GPU kept spx while the other flipped to qpx
	mixed := map[string]map[string]interface{}{"a": gpu("spx", "nps1"), "b": gpu("qpx", "nps1")}
	// an SR-IOV VF reports spx and nps1 but cannot change them
	vf := map[string]map[string]interface{}{"a": {"computePartitionType": "spx", "memoryPartitionType": "nps1", "computePartitionFixed": true}}
	for _, tc := range []struct {
		name     string
		strategy ResourceNamingStrategy
		gpus     map[string]map[string]interface{}
		want     string
	}{
		{"no gpus", StrategySingle, nil, ""},
		{"rdna single", StrategySingle, rdna, "gpu"},
		{"rdna mixed", StrategyMixed, rdna, "gpu"},
		{"spx single", StrategySingle, spx, "gpu"},
		{"spx mixed", StrategyMixed, spx, "spx_nps1"},
		{"vf single", StrategySingle, vf, "gpu"},
		{"vf mixed", StrategyMixed, vf, "gpu"},
		{"mixed node single", StrategySingle, mixed, "gpu"},
		{"mixed node mixed", StrategyMixed, mixed, "qpx_nps1,spx_nps1"},
	} {
		got := resourceNames(tc.strategy, tc.gpus)
		sort.Strings(got)
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s: resources = %v, want %s", tc.name, got, tc.want)
		}
	}
}
