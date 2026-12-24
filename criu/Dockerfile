FROM debian:12 AS build
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    git build-essential libprotobuf-dev libprotobuf-c-dev \
    protobuf-c-compiler protobuf-compiler python3-protobuf \
    libcap-dev libnl-3-dev libnet-dev pkg-config curl ca-certificates \
    gnutls-dev uuid-dev liblz4-dev

WORKDIR /workspace
# By default CRIU is built from our fork at a pinned commit. The fork already
# contains everything in criu/*.patch (some of them in the form that went into
# upstream) and is the place for further CRIU work. To build stock upstream
# plus those patches instead:
#   --build-arg CRIU_REPO=https://github.com/checkpoint-restore/criu.git
#   --build-arg CRIU_REF=v4.2.1 --build-arg CRIU_PATCHES=true
# When the pinned commit changes, bump the image tag (CRIU_TAG in the Makefile and
# the workflows, the installer and manager defaults and config/production). A test
# in cmd/installer checks that they all agree.
ARG CRIU_REPO=https://github.com/visrah/criu.git
ARG CRIU_REF=edf41c4dcdb2266d2557969286848ff65b22552d
ARG CRIU_PATCHES=false
RUN git clone $CRIU_REPO criu
WORKDIR /workspace/criu
ADD criu/*.patch /workspace/patches/
RUN git checkout $CRIU_REF
RUN if [ "$CRIU_PATCHES" = "true" ]; then git apply /workspace/patches/*.patch; fi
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
