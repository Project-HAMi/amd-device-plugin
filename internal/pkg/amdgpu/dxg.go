package amdgpu

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"time"

	"github.com/golang/glog"
)

// WSL exposes one partition through /dev/dxg, without PCI, DRM or KFD.
// These identifiers are for HAMi only. ROCr addresses the GPU by index.
const DXGBDF = "0000:00:00.0"
const DXGUUID = "GPU-DXG0000000000000"

// DXGAvailable reports whether the node exposes the WSL device.
func DXGAvailable() bool {
	_, err := os.Stat("/dev/dxg")
	return err == nil
}

// DXGInfo holds the properties returned by the isolated ROCDXG helper.
type DXGInfo struct {
	DeviceCapacity
	ProductName               string
	GFXVersion, ComputeQueues int64
}

// DXCoreSubdir is relative to the node's /usr/lib, mounted at /opt/dxcore.
func DXCoreSubdir() string {
	if _, err := os.Stat("/opt/dxcore/wsl/lib/libdxcore.so"); err == nil {
		return "/wsl/lib"
	}
	return ""
}

func discoverDXG(gpus map[string]map[string]interface{}) {
	if _, exists := gpus[DXGBDF]; exists {
		glog.Warningf("WSL: reserved identifier %s already in use", DXGBDF)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const rocm = "/opt/rocm-7.2.4"
	cmd := exec.CommandContext(ctx, rocm+"/bin/dxg-info")
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+rocm+"/lib:/opt/dxcore"+DXCoreSubdir())
	out, err := cmd.Output()
	if err != nil {
		glog.Warningf("WSL: DXG discovery failed: %v", cmp.Or(ctx.Err(), err))
		return
	}
	var info DXGInfo
	if err := json.Unmarshal(out, &info); err != nil || info.CUCount <= 0 || info.VRAMMiB <= 0 {
		glog.Warningf("WSL: invalid GPU properties: %q", out)
		return
	}
	addDXG(gpus, info)
}

func addDXG(gpus map[string]map[string]interface{}, info DXGInfo) {
	// Keep logical indices distinct from DRM nodes, even for excluded cards.
	card, render := 0, 128
	for _, gpu := range gpus {
		card = max(card, gpu["card"].(int)+1)
		render = max(render, gpu["renderD"].(int)+1)
	}
	gpus[DXGBDF] = map[string]interface{}{
		"card": card, "renderD": render, "devID": DXGBDF,
		"nodeId": -1, "numaNode": -1,
		"computePartitionType": "", "computePartitionFixed": false, "memoryPartitionType": "",
		"dxg": info,
	}
}
