package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Project-HAMi/amd-device-plugin/internal/pkg/amdgpu"
)

func writeAndReadCDISpec(t *testing.T, dir string, gpus map[string]map[string]interface{}) cdiSpec {
	t.Helper()
	if err := writeCDISpec(dir, gpus); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "amd.com-gpu.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec cdiSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestWriteCDISpec(t *testing.T) {
	dir := t.TempDir()
	gpus := map[string]map[string]interface{}{"0000:06:00.0": {"card": 1, "renderD": 129}}
	spec := writeAndReadCDISpec(t, dir, gpus)
	if spec.Kind != "amd.com/gpu" || len(spec.Devices) != 1 || spec.Devices[0].Name != "card1" {
		t.Fatalf("unexpected spec %+v", spec)
	}
	nodes := spec.Devices[0].ContainerEdits.DeviceNodes
	if len(nodes) != 2 || nodes[0].Path != "/dev/dri/card1" || nodes[1].Path != "/dev/dri/renderD129" {
		t.Errorf("device nodes %+v", nodes)
	}
	if got := spec.ContainerEdits.DeviceNodes; len(got) != 1 || got[0].Path != "/dev/kfd" {
		t.Errorf("shared nodes %+v", got)
	}
	if cdiDeviceName(1) != "amd.com/gpu=card1" {
		t.Errorf("cdiDeviceName(1) = %s", cdiDeviceName(1))
	}
	if err := writeCDISpec(dir, map[string]map[string]interface{}{"x": {}}); err == nil {
		t.Error("GPU without card should fail")
	}

	gpus[amdgpu.DXGBDF] = map[string]interface{}{"dxg": amdgpu.DXGInfo{}}
	spec = writeAndReadCDISpec(t, dir, gpus)
	if len(spec.ContainerEdits.DeviceNodes) != 0 || len(spec.Devices) != 2 {
		t.Fatal(spec)
	}
	kfd, dxg := spec.Devices[0].ContainerEdits.DeviceNodes, spec.Devices[1].ContainerEdits.DeviceNodes
	if len(kfd) != 3 || kfd[2].Path != "/dev/kfd" || len(dxg) != 1 || dxg[0].Path != "/dev/dxg" {
		t.Fatal(spec)
	}
}
