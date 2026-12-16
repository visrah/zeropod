FROM debian:12 AS build
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    git build-essential libprotobuf-dev libprotobuf-c-dev \
    protobuf-c-compiler protobuf-compiler python3-protobuf \
    libcap-dev libnl-3-dev libnet-dev pkg-config curl ca-certificates \
    gnutls-dev uuid-dev

WORKDIR /workspace
RUN git clone https://github.com/checkpoint-restore/criu.git
WORKDIR /workspace/criu
ADD criu/*.patch .
ARG CRIU_VERSION=v4.2.1
RUN git checkout $CRIU_VERSION
RUN git apply *.patch
# CRIU only keeps its kernel feature cache on a tmpfs. The default location is
# /run, which is not a tmpfs on every node. Without the cache every dump and
# restore re-probes the kernel, which cost 30 ms per wake in our tests. /dev/shm
# is a tmpfs on every node, but world writable and CRIU trusts the file without
# checking its owner. The shim creates /dev/shm/zeropod as a root-only (0700)
# directory. If it is missing or the path is not a tmpfs, CRIU skips the cache.
ARG CRIU_RUNDIR=/dev/shm/zeropod
RUN make -j $(nproc) RUNDIR=$CRIU_RUNDIR

# copy all libraries that criu needs except libc as replacing libc is not that
# straight-forward.
RUN mkdir criu-libs/ && \
    for l in $(ldd criu/criu | awk '{ print $3 }'); do cp $l criu-libs/; done && \
    rm criu-libs/libc.so*

# we just add libs and binaries from scratch so this image can be used with
# containerd's client.Install.
FROM scratch AS export-stage
COPY --from=build /workspace/criu/criu/criu /bin/
COPY --from=build /workspace/criu/criu-libs /lib/
