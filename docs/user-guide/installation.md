# Installation

## Prerequisites

- Linux amd64 nodes with ROCm-supported AMD GPUs, the `amdgpu` kernel driver, `/dev/kfd` and `/dev/dri`. See the [ROCm installation guide](https://rocm.docs.amd.com/projects/install-on-linux/en/latest/) for drivers.
- Check that `lspci -k` shows `amdgpu` in use for the GPU, not only that the module is loaded. On an Instinct MI325X (PCI `0x74b9`) the in-tree `amdgpu` of kernels 6.8 and 7.0 did not bind to the card. It worked with kernel 6.14 and `amdgpu-dkms` 6.16.13 from the ROCm 7.2.4 repository; that DKMS version does not build on kernels 6.17 and 7.0. The memory cap through the dmem cgroup needs kernel 6.14 or newer.
- Kubernetes with the [HAMi scheduler](https://github.com/Project-HAMi/HAMi) installed. HAMi schedules `amd.com/gpu`, `amd.com/gpucores` and `amd.com/gpumem` out of the box. Install it with its own device plugin disabled if the cluster has no NVIDIA GPUs:

  ```bash
  helm repo add hami-charts https://project-hami.github.io/HAMi/
  helm install hami hami-charts/hami -n kube-system --set devicePlugin.enabled=false
  ```

- Remove any other plugin that registers `amd.com/gpu` on the same nodes, such as the upstream ROCm device plugin. Kubelet cannot serve one resource from two plugins. Checked with the upstream plugin as a second DaemonSet on the MI325X host: kubelet refuses the second registration (`device plugin already connected`), the plugin that registered first keeps serving and Pods keep working.

## Install the device plugin

```bash
helm upgrade --install amd-gpu ./helm/amd-gpu --namespace kube-system --create-namespace
```

The chart creates the DaemonSet, the ServiceAccount and RBAC the plugin needs to write node and pod annotations, and a `postStart` hook that copies the `libamvgpu.so` memory hook to `/usr/local/vgpu` on each node. See [Configuration](configuration.md) for the values.

The chart and the image have to come from the same commit or release. The image tag defaults to the chart `appVersion`, which is a published release; a chart from `main` passes flags that a published image does not know, and its Pod stops with a usage message. To run `main`, build the image from the same checkout and set `dp.image.repository` and `dp.image.tag`. Checked on the MI325X host: the published 0.0.2 and 0.0.3 images work with their own charts, with a GPU Pod kept running through upgrade and rollback.

### WSL

On WSL 2 and Hyper-V GPU-PV, the plugin detects AMD GPUs through `/dev/dxg`. Workloads need a DXG-compatible ROCm runtime.

On DXG, `amd.com/gpumem` relies on the HIP hook (`libamvgpu.so`). The kernel dmem cap is unavailable. HAMi accounts for CUs, but the runtime may ignore `HSA_CU_MASK`. For concurrent slices, request a share of the cores with `amd.com/gpucores` as well as memory.

- Pass `--set dp.dxg.enabled=true` to Helm to mount the host's `/usr/lib` read-only at `/opt/dxcore`. DXCore must be in `/usr/lib/wsl/lib` or `/usr/lib`.
- For GPUs missing from ROCDXG 1.2.2, mount a [supplemental device ID file](https://github.com/ROCm/librocdxg/blob/v1.2.2/data/dids.conf) at `/opt/rocm-7.2.4/share/rocdxg/dids.conf` in the device plugin container.

### Nodes that use the AMD DRA driver

A node labelled `hami.io/amd-mode=dra` runs the AMD DRA driver ([amd-dra-driver](https://github.com/Project-HAMi/amd-dra-driver), installed by HAMi-DRA with `drivers.amd.enabled`) instead of this plugin. The chart's default `affinity` keeps the device plugin and monitor off such nodes: both would hand out the same GPU, and the HAMi scheduler does not see DRA claims. Set `affinity` to another value only if no node runs the DRA driver.

## Verify

```bash
kubectl -n kube-system get pods -l name=amd-gpu-dp-ds
kubectl get node <node> -o jsonpath='{.status.allocatable.amd\.com/gpu}'
kubectl get node <node> -o jsonpath='{.metadata.annotations.hami\.io/node-amd-register}'
```

`amd.com/gpu` is the number of GPUs times their share count: by default 2 per gfx12 GPU and 10 per other GPU. The annotation lists each GPU's UUID, product name, VRAM and CU count, plus `custominfo` with the PCI BDF, compute-queue count, `cuPerWGP` and, on GPUs linked over XGMI, `xgmiPeers`, the BDFs of the GPUs each one reaches over XGMI. A GPU the exporter reports unhealthy is published with `health` omitted (false), which the HAMi scheduler refuses with `CardNotHealth`.

## Optional components

- **GPU health from the AMD Device Metrics Exporter.** Install the [exporter](https://github.com/ROCm/device-metrics-exporter) with its gRPC socket enabled at `/var/lib/amd-metrics-exporter/`. The plugin then also uses the per-GPU health the exporter reports, for example after ECC errors. Without it, the plugin still checks that each GPU's device node can be opened.
- **GPU metrics.** Set `monitor.enabled=true` in the Helm chart to run `k8s-vgpu-monitor` on each GPU node. It serves Prometheus metrics on `:9394` under the metric names of the HAMi NVIDIA vGPUmonitor: `hami_vgpu_memory_used_bytes` and `hami_vgpu_memory_limit_bytes` per container, and `hami_host_gpu_memory_used_bytes`, `hami_host_gpu_memory_total_bytes`, `hami_host_gpu_utilization_ratio`, `hami_host_gpu_temperature_celsius` and `hami_host_gpu_power_usage_watts` per GPU. Container memory comes from the dmem cgroup controller, so it needs the systemd cgroup driver and a kernel with the controller. Per-container utilization is not reported, because the kernel does not account compute time per process.

  The container memory limit uses a finite container-level dmem cap first, then the matching container/GPU allocation in `hami.io/amd-devices-allocated`. This includes percentage and scheduler-defaulted memory requests. Without a matching allocation, an explicit `amd.com/gpumem` request is the fallback. The shared Pod cgroup cap is not reported as each container's limit.

- **Node labeller.** `k8s-ds-amdgpu-labeller.yaml` deploys the upstream labeller, which adds `amd.com/gpu.*` node labels such as VRAM, CU count, device ID and family:

  ```bash
  kubectl apply -f k8s-ds-amdgpu-labeller.yaml
  ```

  The optional labeller only labels native KFD GPUs. HAMi schedules DXG workloads through the device plugin without node labels.

## Troubleshooting

- **No `amd.com/gpu` on the node.** Read the plugin log with `kubectl -n kube-system logs ds/amd-gpu-device-plugin-daemonset`. Check that `/dev/kfd` and `/dev/dri` exist on the host and that no other plugin owns `amd.com/gpu`.
- **A sliced pod fails with `UnexpectedAdmissionError`.** The GPU has no free CUs for the request, often because of slices rounded up to whole WGPs on RDNA. A HAMi scheduler that reads `cuPerWGP` keeps such pods `Pending` instead.
- **A sliced pod ignores its memory limit or fails to start.** The hook needs glibc 2.34 or newer: musl and static images ignore it, and older glibc images fail with `GLIBC_2.34 not found`. Use a newer image. With `dp.muslFailClosed` on, the first pod using an image that is not on the node yet is refused with `image is not on the node yet` while the plugin pulls it; run it again. dmem is on by default and caps VRAM without the hook where the node supports it; for older glibc images also enable `dp.muslFailClosed` so the plugin leaves the hook out (see [Configuration](configuration.md)).

## Uninstall

```bash
helm uninstall amd-gpu -n kube-system
```
