# Copyright 2024 Advanced Micro Devices, Inc.  All rights reserved.
#
#  Licensed under the Apache License, Version 2.0 (the "License");
#  you may not use this file except in compliance with the License.
#  You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
#  Unless required by applicable law or agreed to in writing, software
#  distributed under the License is distributed on an "AS IS" BASIS,
#  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#  See the License for the specific language governing permissions and
#  limitations under the License.
# AMD SMI 27 (ROCm 10.0), the same library as the main image; see Dockerfile.
FROM ghcr.io/project-hami/amd-dra-driver:0.5.0@sha256:dc0af3c28cd9e6a6ef50459f57076325b5bce916d551f444e60f9a15b35f9ad4 AS amdsmi-lib

FROM rocm/dev-ubuntu-22.04:7.2.4@sha256:a50a8547101ac9e7c35848ff609a56335214b789b468c9eb05dcd006a4a38c25 AS hami-core
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    cmake build-essential \
    && rm -rf /var/lib/apt/lists/*
COPY amd-hami-core/ /build/amd-hami-core/
RUN cd /build/amd-hami-core && make -f Makefile.hip clean all

FROM registry.access.redhat.com/ubi9/ubi:9.9@sha256:1e9f0ed9fceafb40878bc1705ff124aa150e3fed873f18c42cdc2dded319e0a8 AS builder
USER root
RUN dnf install -y 'dnf-command(config-manager)' && \
    dnf config-manager --add-repo=https://mirror.stream.centos.org/9-stream/BaseOS/x86_64/os/ && \
    dnf config-manager --add-repo=https://mirror.stream.centos.org/9-stream/AppStream/x86_64/os/ && \
    rpm --import https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official && \
    dnf install git pkgconfig gcc gcc-c++ make glibc-devel binutils libdrm-devel hwloc-devel wget tar gzip -y && \
    dnf clean all
RUN wget https://golang.org/dl/go1.27.5.linux-amd64.tar.gz && \
    echo "174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91  go1.27.5.linux-amd64.tar.gz" | sha256sum -c - && \
    tar -C /usr/local -xzf go1.27.5.linux-amd64.tar.gz && \
    rm go1.27.5.linux-amd64.tar.gz
# The AMD SMI header from ROCm 7.2.4, linked against the AMD SMI 27 library.
RUN printf '[rocm]\nname=ROCm 7.2.4\nbaseurl=https://repo.radeon.com/rocm/el9/7.2.4/main\nenabled=1\ngpgcheck=1\ngpgkey=https://repo.radeon.com/rocm/rocm.gpg.key\n' > /etc/yum.repos.d/rocm.repo && \
    dnf install -y amd-smi-lib && \
    dnf clean all
COPY --from=amdsmi-lib /usr/lib64/libamd_smi.so.27.0.0 /usr/lib64/librocm_sysdeps_*.so* /opt/rocm/lib/
RUN ln -sf libamd_smi.so.27.0.0 /opt/rocm/lib/libamd_smi.so
ENV PATH="/usr/local/go/bin:${PATH}"
ENV GOPATH="/go"
RUN mkdir -p /go/src/github.com/Project-HAMi/amd-device-plugin
ADD . /go/src/github.com/Project-HAMi/amd-device-plugin
WORKDIR /go/src/github.com/Project-HAMi/amd-device-plugin/cmd/k8s-device-plugin
RUN go install \
    -ldflags="-X main.gitDescribe=$(git -C /go/src/github.com/Project-HAMi/amd-device-plugin/ describe --always --long --dirty)"
# ROCDXG needs GLIBCXX_3.4.30, newer than UBI 9 provides.
COPY --from=hami-core /usr/lib/x86_64-linux-gnu/libstdc++.so.6 /tmp/opt/rocm/lib/
COPY --from=hami-core /opt/rocm/include/hsakmt/ /usr/local/include/
ADD --checksum=sha256:28ded1254811192ebace1f76c0227580184af7b27ab2475fb9728295a702d541 https://github.com/ROCm/librocdxg/releases/download/v1.2.2/rocdxg-roct_1.2.2_amd64.deb /tmp/rocdxg.deb
RUN ar p /tmp/rocdxg.deb data.tar.gz | tar -xz -C /tmp ./opt/rocm && \
    CGO_LDFLAGS="-L/tmp/opt/rocm/lib -Wl,-rpath-link,/tmp/opt/rocm/lib" \
        go build -ldflags="-s -w" -o /tmp/opt/rocm/bin/dxg-info ../../internal/pkg/amdgpu/dxg_query.go

FROM registry.access.redhat.com/ubi9/ubi-init:9.9@sha256:369b1cbb5a2aa6915d1378db9a27cf57a4899287feff21e0e2ea5a928c6fe802
LABEL \
    name="amd-k8s-device-plugin" \
    maintainer="Project-HAMi maintainers" \
    vendor="Project-HAMi" \
    version="0.0.4" \
    release="0.0.4" \
    summary="The AMD K8s Device Plugin enables the registration of AMD GPUs in your Kubernetes cluster for compute workloads." \
    description="The AMD K8s Device Plugin enables the registration of AMD GPUs in your Kubernetes cluster for compute workloads. With the appropriate hardware and this plugin deployed in your Kubernetes cluster, you will be able to run jobs that require AMD GPU."
RUN mkdir -p /licenses && \
    dnf install -y ca-certificates libdrm && \
    rpm --import https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official && \
    dnf install -y 'dnf-command(config-manager)' && \
    dnf config-manager --add-repo=https://mirror.stream.centos.org/9-stream/BaseOS/x86_64/os/ && \
    dnf config-manager --add-repo=https://mirror.stream.centos.org/9-stream/AppStream/x86_64/os/ && \
    dnf install -y hwloc && \
    dnf clean all
COPY --from=amdsmi-lib /usr/lib64/libamd_smi.so.27.0.0 /usr/lib64/librocm_sysdeps_*.so* /opt/rocm/lib/
RUN ln -s libamd_smi.so.27.0.0 /opt/rocm/lib/libamd_smi.so.27
ENV LD_LIBRARY_PATH=/opt/rocm/lib
ADD ./LICENSE /licenses/LICENSE
RUN mkdir -p /opt/hami/bin /opt/hami/lib/amd
COPY --from=builder /tmp/opt/rocm/ /opt/rocm-7.2.4/
WORKDIR /root/
COPY --from=builder /go/bin/k8s-device-plugin .
COPY --from=hami-core /build/amd-hami-core/build-hip/libamvgpu.so /opt/hami/lib/amd/libamvgpu.so
COPY --from=builder /go/src/github.com/Project-HAMi/amd-device-plugin/scripts/amd-vgpu-init.sh /opt/hami/bin/amd-vgpu-init.sh
RUN chmod 0555 /opt/hami/bin/amd-vgpu-init.sh \
    && test -s /opt/hami/lib/amd/libamvgpu.so
CMD ["./k8s-device-plugin", "-logtostderr=true", "-stderrthreshold=INFO", "-v=5"]
