//go:build ignore

// Built separately so driver failures cannot stop KFD discovery.
package main

/*
#cgo LDFLAGS: -lrocdxg
struct kfd_runtime_info;
struct kfd_ioctl_dbg_trap_args;
struct kfd_dbg_device_info_entry;
#include <hsakmt.h>
// Match KFD's decimal gfx_target_version encoding.
static unsigned gfxVersion(HSA_ENGINE_ID id) {
    return id.ui32.Major * 10000 + id.ui32.Minor * 100 + id.ui32.Stepping;
}
static HSAuint64 bankSize(HsaMemoryProperties *m) { return m->SizeInBytes; }
*/
import "C"

import (
	"encoding/json"
	"log"
	"os"
	"unicode/utf16"
)

func check(status C.HSAKMT_STATUS) {
	if status != C.HSAKMT_STATUS_SUCCESS {
		log.Fatalf("ROCDXG status %d", status)
	}
}

func main() {
	check(C.hsaKmtOpenKFD())
	defer C.hsaKmtCloseKFD()
	var system C.HsaSystemProperties
	check(C.hsaKmtAcquireSystemProperties(&system))
	defer C.hsaKmtReleaseSystemProperties()
	for i := range system.NumNodes {
		var n C.HsaNodeProperties
		check(C.hsaKmtGetNodeProperties(i, &n))
		if n.VendorId != 0x1002 || n.NumFComputeCores == 0 {
			continue
		}
		if n.NumSIMDPerCU == 0 || n.NumMemoryBanks == 0 {
			break
		}
		banks := make([]C.HsaMemoryProperties, n.NumMemoryBanks)
		check(C.hsaKmtGetNodeMemoryProperties(i, n.NumMemoryBanks, &banks[0]))
		var vram uint64
		for j, b := range banks {
			if b.HeapType == C.HSA_HEAPTYPE_FRAME_BUFFER_PRIVATE || b.HeapType == C.HSA_HEAPTYPE_FRAME_BUFFER_PUBLIC {
				vram += uint64(C.bankSize(&banks[j]))
			}
		}
		name := make([]uint16, 0, len(n.MarketingName))
		for j := 0; j < len(n.MarketingName) && n.MarketingName[j] != 0; j++ {
			name = append(name, uint16(n.MarketingName[j]))
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
			"ProductName": string(utf16.Decode(name)),
			"GFXVersion":  C.gfxVersion(n.EngineId), "ComputeQueues": n.NumCpQueues,
			"CUCount": n.NumFComputeCores / n.NumSIMDPerCU, "VRAMMiB": vram >> 20,
		}); err != nil {
			log.Fatal(err)
		}
		return
	}
	log.Fatal("no usable AMD DXG adapter")
}
