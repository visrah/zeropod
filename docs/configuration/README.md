# Configuration

> [!IMPORTANT]
> Features/Flags that are marked as experimental might change form in the future
> or could be removed entirely in future releases depending on stability and
> need.

A pod can make use of zeropod only if the `runtimeClassName` is set to
`zeropod`. See this minimal example of a pod:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: nginx
  labels:
    app: nginx
spec:
  runtimeClassName: zeropod
  containers:
    - name: nginx
      image: nginx
      ports:
        - containerPort: 80
```

## Probes

Zeropod is able to intercept liveness probes while the container process is
scaled down to ensure the application is not restored for probes. This works
only for HTTP and TCP probes; gRPC and exec probes will wake the container up.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: nginx
  annotations:
    zeropod.ctrox.dev/scaledown-duration: 10s
spec:
  runtimeClassName: zeropod
  containers:
    - name: nginx
      image: nginx
      ports:
        - containerPort: 80
      livenessProbe:
        httpGet:
          port: 80
```

In this example, the container will be scaled down 10 seconds after starting
even though we have defined a probe. Zeropod will take care of replying to the
probe when the container is scaled down. Whenever the container is running, the
probe traffic will be forwarded to the app just like normal traffic. You can
also customize the path and headers of the probe; just be mindful of their
size. To reduce memory usage, by default, zeropod will only read the
first `1024` bytes of each request to detect an HTTP probe. If the probe is
larger than that, traffic will just be passed through and the app will be
restored on each probe request. In that case, the limit can be increased with the
[probe buffer size](#zeropodctroxdevprobe-buffer-size) annotation.

### HTTPS probes

Probes with `scheme: HTTPS` are answered while the container is scaled down,
too. Zeropod completes the TLS handshake with a self-signed certificate and
replies `200` to requests with a `kube-probe/` user agent. Kubelet does not
verify probe certificates, so this works with applications that serve their
probes over TLS, for example the instance manager of CloudNativePG on port
8000. The probe port must be in the [ports map](#ports-map).

A TLS connection from the kubelet address that is not a probe restores the
container and is closed, the client has to retry. A probe with a custom
`User-Agent` header is treated the same way, so keep the default user agent on
HTTPS probes.

## Annotations

The behavior of zeropod can be adjusted with a number of pod annotations.

containerd only passes a pod annotation to the shim if it is listed in
`pod_annotations` of the zeropod runtime config. The installer keeps that list
current: when it runs on a node that already has zeropod and the list lacks an
annotation of this version, it adds the missing entries (entries you added by
hand and the rest of the file stay as they are) and restarts containerd. When
the list is current it changes nothing and does not restart. An annotation
that is missing from the list has no effect and produces no error.

### Container Names

```yaml
zeropod.ctrox.dev/container-names: "nginx,sidecar"
```

A comma-separated list of container names in the pod that should be considered
for scaling to zero. If unset or empty, all containers will be considered.

### Ports Map

```yaml
zeropod.ctrox.dev/ports-map: "nginx=80,81;sidecar=8080"
```

Ports-map configures the ports our to-be-scaled-down application(s) are
listening on. As ports have to be matched with containers in a pod, the key is
the container name and the value is a comma-delimited list of ports. Any TCP
connection on one of these ports will restore an application. If this annotation
is not specified, zeropod will try to find the listening ports automatically.
Use this option in case this fails for your application.

### Scale Down Duration

```yaml
zeropod.ctrox.dev/scaledown-duration: 10s
```

Configures how long to wait before scaling down again after the last connection.
The duration is reset whenever a new connection is detected. Setting it to `0`
disables scaling down. If unset, it defaults to 1 minute.

### Pre-dump

```yaml
zeropod.ctrox.dev/pre-dump: "true"
```

Executes a pre-dump before the full checkpoint and process stop. This can reduce
the checkpoint time in some cases, but testing has shown that it also has a small
impact on restore time, so YMMV. The default is `false`. See [the CRIU
docs](https://criu.org/Memory_changes_tracking) for details on what this does.

### Disable Checkpointing

```yaml
zeropod.ctrox.dev/disable-checkpointing: "true"
```

Disables checkpointing completely when scaling down. This option was introduced
for testing purposes to measure how fast some applications can be restored from
a complete restart instead of from memory images. If enabled, the process will
be killed on scale-down and all state is lost. This might be useful for some
use cases where the application is stateless and super fast to start up.

### CPU Activity Threshold

```yaml
zeropod.ctrox.dev/cpu-activity-threshold: "2"
```

By default only incoming TCP traffic counts as activity. A process that is busy
without any traffic (a database vacuuming or running a long query, a worker
processing a queue) looks idle and gets checkpointed in the middle of its work.
With this set, the average CPU usage of the container since the last check is
compared to the threshold (percent of one CPU) and scale-down is delayed by
another `scaledown-duration` while it is above. Disabled by default. Works
on cgroup v2 (`cpu.stat`) and v1 (`cpuacct.usage`). If the usage can't be read, scale-down is not blocked.

### Databases and caches

PostgreSQL, MySQL and Valkey/Redis can be checkpointed with CRIU, but a few
things are different from a stateless app:

* Established client connections do not survive. They are closed on checkpoint
  (`tcp-close`), so the first use of a pooled connection after wake-up fails
  unless the client pool validates connections or retries.
* Use `cpu-activity-threshold` so background work or a long query is not
  frozen. Set `scaledown-duration` longer than your longest query.
* If a checkpoint fails, zeropod falls back to killing the container for the
  rest of its life. For a database that means crash recovery on the next
  start, so set `stop-signal` (see [Stop Signal](#stop-signal-and-stop-timeout))
  to make the fallback a clean shutdown.
* Restore time grows with the memory the database has touched, for example
  with the size of the buffer pool or `shared_buffers`. Keep them small for
  databases that scale to zero.
* The data directory has to be on a volume that nothing else writes to while the
  container is scaled down. Open files are checked on restore and a changed
  size fails the restore.
* PostgreSQL keeps a small SysV shared memory segment. In a pod the container
  joins the IPC namespace of the pod, so the segment outlives the checkpointed
  process and CRIU fails on restore with `Failed to create shm set: File
  exists`. Before a restore the shim removes SysV shared memory segments that
  no process is attached to from that namespace. Containers that share the
  namespace with a database should not keep unattached segments around.
* MariaDB 10.6 and newer use `io_uring` for InnoDB and CRIU can't dump it
  (`Unknown shit 600 (anon_inode:[io_uring])`, checkpoint failed). Start it
  with `--innodb-use-native-aio=0`. MySQL 8.0 and its libaio did not need this.
* A client connected over a unix socket from outside the container's processes
  makes the checkpoint fail (CRIU can't dump half of a unix connection).

Measured with CRIU 4.2.1 and this repo's patches on a 6.18 kernel, checkpointing
and restoring the database process directly (not through zeropod, containerd and
runc), local disk, image still in the page cache, one idle client connected:

| Database | Memory touched | Image | Checkpoint | Restore until ready |
| --- | --- | --- | --- | --- |
| Redis 7.0, 300k keys | 71 MB | 61 MB | 0.09 s | 0.08 s |
| PostgreSQL 16, 2M rows | 78 MB | 50 MB | 0.12 s | 0.10 s |
| PostgreSQL 16, 8M rows, 1GB shared_buffers warmed | 700 MB | 755 MB | 0.50 s | 0.45 s |
| MySQL 8.0, 2M rows, 512MB buffer pool | 634 MB | 598 MB | 0.41 s | 0.32 s |

All rows were intact after restore and writes worked. A normal start of the same
MySQL data directory took 0.58s. These numbers do not include the activator,
containerd or a cold page cache, so measure on your own nodes.

The same databases were also run through the zeropod shim (containerd, runc,
this repo's CRIU, legacy activator, scale-down after 5 to 6s idle, data on a
bind mounted directory, clients connecting over a veth like a pod network, so
no Kubernetes). The time is what a client sees for its first request after the
scale-down, including the connection hand-over:

| Database | Checkpoint | Restore | First request |
| --- | --- | --- | --- |
| Redis 7.0, 300k keys | 0.25 s | 0.14 s | 0.15 s |
| PostgreSQL 16, 2M rows | 0.28 s | 0.16 s | 0.23 s |
| MySQL 8.0, 1M rows, 256MB buffer pool | 0.42 s | 0.26 s | 0.32 s |

In k3s v1.33 (runc, cgroup v1, 1.5M-row table, 128MB shared_buffers,
500m/512Mi requests) PostgreSQL woke in 253 to 258 ms measured from the client
including `psql` start-up, MySQL (500k rows, 256MB buffer pool) in 445 to 464 ms,
and Redis (300k keys) in 149 to 174 ms. Scale-down took 0.11 s, 0.38 s and 0.25 s.
All three scaled their pod requests to 1m / 1Ki while scaled down.

Measured on k3s v1.33.13 (4 vCPU VM, cgroup v1, virtual disk, in-place scaling
on), first query from a new client after scale-down, in ms. The baseline is the
same client command against the running database, so it includes client
start-up and authentication. Warm is the median of three wakes, cold is the
first wake after `echo 3 > /proc/sys/vm/drop_caches`:

| Database | Data | Baseline | Warm wake | Cold-cache wake | Scale-down |
| --- | --- | --- | --- | --- | --- |
| Valkey 8 | 300k keys, 60 MB | 5 | 194 | 590 | 252 ms |
| memcached | 200k items, 100 MB | 25 | 187 | 307 | 253 ms |
| PostgreSQL 16 | 1.5M rows | 101 | 314 | 344 | 285 ms |
| MySQL 8.0 | 500k rows | 166 | 421 | 694 | 350 ms |
| MariaDB 10.11 | 500k rows | 71 | 270 | 334 | 308 ms |

The same test on k3s v1.36.7 (cgroup v1 allowed for the kubelet with
`failCgroupV1: false`, since the sandbox has no cgroup v2; in-place resize
worked) gave warm wakes of 171 to 204 ms (Valkey), 182 to 205 (memcached),
287 to 324 (MariaDB), 244 to 279 (PostgreSQL) and 362 to 458 (MySQL), and cold
wakes of 747, 355, 332, 464 and 806 ms. A single cold sample is noisy: a
prefetch of the snapshot files was tried and made no consistent difference over
six cold wakes per engine, so it was not kept.

A cold page cache can cost several hundred ms on top, because the snapshot is
read from disk. Every wake preserved the data and writes made between wakes.

Requests after the first one took 6 to 66 ms. A client connection that was open
during the scale-down is broken (for example `Lost connection to MySQL server
during query`), a new connection wakes the database again. Without
checkpointing and without `stop-signal`, PostgreSQL logged `not properly shut
down; automatic recovery in progress` on every wake and the first client got
`the database system is starting up`; with `stop-signal: SIGINT` it shut down
cleanly and the first query worked. This was a single small host with cgroup v1,
local disk and a warm page cache.

#### CloudNativePG

CloudNativePG (CNPG) needs a few extra steps. Tested with operator 1.31.0 and
a single instance on k3s 1.36.

* The Cluster resource has no `runtimeClassName`. Add it with a mutating
  admission policy, Kyverno or a webhook that matches the instance pods
  (label `cnpg.io/podRole: instance`). Put the zeropod annotations under
  `spec.inheritedMetadata.annotations` and list both ports in the ports map,
  for example `postgres=5432,8000`.
* The instance manager is a Go program that opens an MPTCP socket, which CRIU
  cannot dump (`Unsupported proto 262 for socket`). Set
  `spec.env: [{name: GODEBUG, value: multipathtcp=0}]` on the Cluster.
* The operator reconciles on every pod update, polls the instance on port 8000
  and wakes the pod again right after each scale down. Two manager features
  produce pod updates: status labels and in-place resource scaling. Put
  `zeropod.ctrox.dev/disable-status-labels: "true"` and
  `zeropod.ctrox.dev/disable-in-place-scaling: "true"` under
  `spec.inheritedMetadata.annotations` when the cluster is created (a pod that is
  already scaled down keeps its reduced requests). The tradeoff: with in-place scaling
  disabled the pod's resource requests do not drop while it sleeps. Without
  the second annotation, a Cluster that sets resources flaps between asleep
  and awake (tested).
* Probes use HTTPS on port 8000. Zeropod answers them while scaled down, see
  [HTTPS probes](#https-probes).
* Use `instances: 1`. With a streaming replica neither pod scales down: the
  replica keeps a permanent connection to the primary (tested with two
  instances, every idle check found activity under a millisecond ago), so
  the container never counts as idle. Scale to zero is for single instance
  clusters.

Measured with CNPG 1.31.0, one instance, PostgreSQL 17 on k3s 1.36.7 (cgroup
v1 VM, 4 vCPU): checkpoint 160 to 300 ms, restore 165 to 223 ms and 208 to 272 ms
for the first query after wake-up (841 ms once with a cold page cache). A
checkpoint of a process of another user needs `CAP_SYS_RESOURCE` in stock CRIU.
The patches in `criu/` make CRIU read the limits from `/proc` instead, so it
also works without the capability. If a checkpoint fails because of MPTCP, the
failure event and the shim log name the cause.

### Restore CPU Boost

```yaml
zeropod.ctrox.dev/restore-cpu-boost: "false"   # or a duration, for example "1500ms"
```

A restore reads the snapshot and rebuilds the process, and the application
then handles the request that woke it. With a small CPU limit the kernel
throttles that work. With this annotation zeropod lifts the CPU limit of the
container (and of its pod cgroup) for the restore and for a short window after
it (1s), then writes the original limits back. It is on by default. Turn it off
with `false` if a container must never use more CPU than its limit, not even
for that window.

Measured with Postgres and a limit of 250m:

* cgroup v1 test node (k3s 1.36 and 1.37): median warm wake 274 ms without and
  83 ms with the boost (5 wakes each).
* cgroup v2 k3s node (containerd config version 2), reported by a user: median
  wake 0.85 s without and 0.39 s with the boost (8 wakes each). We did not run
  this one ourselves.

Storage speed and snapshot size are not helped by this.

### io_uring

CRIU can't checkpoint a process which uses io_uring. MariaDB uses it by default,
so it would never scale down. Zeropod therefore makes `io_uring_setup` fail with
`ENOSYS` in its containers, and applications fall back to other interfaces. It
applies to containers created after the upgrade. To keep io_uring, for a
container which never needs to scale down:

```yaml
zeropod.ctrox.dev/allow-io-uring: "true"
```

### Stop Signal and Stop Timeout

```yaml
zeropod.ctrox.dev/stop-signal: "SIGINT"
zeropod.ctrox.dev/stop-timeout: "30s"
```

Only used when [checkpointing is disabled](#disable-checkpointing). By default
the process is killed with SIGKILL on scale-down. With `stop-signal` set, the
shim sends that signal first, waits up to `stop-timeout` (default `30s`) for the
process to exit, and only kills it if it is still running. Accepted signals are
SIGTERM, SIGINT, SIGQUIT, SIGHUP, SIGUSR1 and SIGUSR2.

This is meant for stateful workloads like databases, where a SIGKILL means
crash recovery (or lost writes) on every wake-up. The data has to live on a
volume that outlives the container. Only the process is stopped and started
again, nothing is checkpointed. The process must install a handler for the
signal, otherwise it is ignored when it runs as PID 1 and the timeout is spent
waiting.

Suggested settings, to be verified for your versions and data sizes:

| Workload | Annotations |
| --- | --- |
| PostgreSQL | `stop-signal: SIGINT` (fast shutdown; SIGTERM waits for clients to disconnect) |
| MySQL / MariaDB | `stop-signal: SIGTERM` |
| Valkey / Redis | `stop-signal: SIGTERM`. This runs the normal SHUTDOWN, which only writes the dataset if a save point or AOF is configured, so make sure one is |

Combine with `disable-checkpointing: "true"` and a `scaledown-duration` longer
than the longest background job, since idle detection only sees inbound TCP
traffic. Wake-up time is the start time of the database itself, so measure it
with your own data directory.

### Hold

```yaml
zeropod.ctrox.dev/hold: "true"
```

Set on a running pod, it stops every further scale down of its containers, also
after a quiet wake, so their processes and memory stay as they are. Unlike the
other annotations it takes effect without a restart: the manager writes
`/var/lib/zeropod/holds/<pod uid>` and the shim looks for it before each scale
down. Removing the annotation allows scaling down again. It does not wake a
container which is already scaled down, and containers started by a shim without
this feature ignore it.

### Disable Probe Detection

```yaml
zeropod.ctrox.dev/disable-probe-detection: "true"
```

Disables the [probe detection mechanism](#probes). If there are probes defined
on a container, they will be forwarded to the container just like any traffic
and will wake it up.

### Probe Buffer Size

```yaml
zeropod.ctrox.dev/probe-buffer-size: "1024"
```

Configures the buffer size of the probe detector. To be able to detect an HTTP
liveness/readiness probe, zeropod needs to read a certain number of bytes from
the TCP stream of incoming connections. This normally does not need to be
adjusted as the default should fit most probes and only needs to be increased in
case the probe contains lots of header data. Defaults to `1024` if unset.

### Connect Timeout

```yaml
zeropod.ctrox.dev/connect-timeout: "5s"
```

Configures how long to wait for the container process to restore when proxying
the initial connections. Defaults to `5s` if unset.

### Proxy Timeout

```yaml
zeropod.ctrox.dev/proxy-timeout: "5s"
```

Configures how long to proxy a connection to the container process after it has
been established. Defaults to `5s` if unset. `0s` disables the limit, the
connection is then proxied until either side closes it. Use `0s` for databases:
the connection that wakes the app is proxied by the shim, and with the default it
is cut after 5 seconds, even in the middle of a transaction.

### Dry Run

```yaml
zeropod.ctrox.dev/dry-run: "true"
```

Runs the scale-down timer exactly as normal (same activity tracking, same
scale-down duration logic) but never actually checkpoints or kills the
process and never enables traffic redirection - the container keeps running
and serving traffic uninterrupted. Instead, zeropod logs when it *would have*
scaled down and when it *would have* restored (also emitted as a Kubernetes
event on the pod, and counted in the `zeropod_dry_run_scale_downs_total`/
`zeropod_dry_run_restores_total` metrics - see [metrics](../metrics.md)).
Use this to evaluate zeropod's behaviour on a workload risk-free before
enabling it for real. If `migrate`/`live-migrate` is also set for the
container, dry-run takes precedence: migrate/live-migrate is disabled with a
warning logged, since the two are contradictory by definition. Note that
in-place resource scaling (`cpu-requests`/`memory-requests`) is also not
previewed - since the container is never actually marked as scaled down, its
resource requests are never touched while dry-run is active.

## Manager/Installer Configuration

Some options can be configured on a node level instead of per pod. These are
exposed as flags on the zeropod-node DaemonSet, so if you just run one version of
the DaemonSet these settings will apply cluster-wide. Some of these settings can
also be toggled with their respective kustomize components.

### General Configuration

* **`-tracker-ignore-localhost`** (default `true`, component `installer`): Tells
  the tracker to ignore traffic from localhost. Useful if a sidecar connects to
  the zeropod container and should not cause a scale-down delay. Note that
  localhost traffic will still cause the container to restore if it's already
  scaled down.

### Orphaned Snapshot Cleanup

After a node crash the shims cannot remove their snapshots, and the recreated
containers get new IDs, so `/var/lib/zeropod/i/<container-id>` dirs are left
behind. They use disk space and contain container memory. The manager can
remove them.

* **`-snapshot-gc`** (default `false`, component `manager`): Enables the cleanup.
  It runs at startup and then every `-snapshot-gc-interval`. It is off by
  default because it deletes data and needs the containerd socket in the manager
  container, which the default DaemonSet does not mount. Mount the host
  `/run/containerd` (or `/run/k3s/containerd` on k3s) and set
  `-containerd-address` accordingly.
* **`-snapshot-gc-dry-run`** (default `false`): Only log what would be removed.
  Recommended for the first run.
* **`-snapshot-gc-grace`** (default `10m`): A dir is only removed if it and
  everything in it has not been modified for this long.
* **`-snapshot-gc-interval`** (default `1h`).
* **`-containerd-address`** (default `/run/containerd/containerd.sock`).

A dir is removed only if its name is a 64 character hex container ID, it is a
real directory (symlinks are skipped), no container with that ID exists in any
containerd namespace, and it is older than the grace period. If containerd
cannot be listed completely, nothing is removed. Each run logs the number of
dirs and bytes removed.

### In-Place Resource Scaling

This makes use of
[InPlacePodVerticalScaling](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/1287-in-place-update-pod-resources)
to automatically update the pod resource requests to a minimum on scale-down
events and revert them again on scale-up. This has been enabled by default since
Kubernetes v1.33 and is enabled by default when using the `production` kustomize
overlay.

* **`-in-place-scaling`** (default `false`, component `manager`): Enables
  in-place pod resource updates.

### Status Labels

To reflect the container scaling status in the Kubernetes API, the manager can set
status labels on a pod. This is enabled by default when using the `production`
kustomize overlay.

The resulting labels have the following structure:

```yaml
status.zeropod.ctrox.dev/<container name>: <container status>
```

So if our pod has two containers, one of them running and one in a scaled-down
state, the labels would be set like this:

```yaml
labels:
  status.zeropod.ctrox.dev/container1: RUNNING
  status.zeropod.ctrox.dev/container2: SCALED_DOWN
```

* **`-status-labels`** (default `false`, component `manager`): Updates pod labels
  to reflect container scaling status.

### Status Events

The manager can also be configured to emit Kubernetes events on scaling events
of a pod. This is enabled by default when using the `production` kustomize
overlay.

* **`-status-events`** (default `false`, component `manager`): Creates status
  events to reflect container scaling status.

### Capacity Eviction

Capacity eviction prevents node out-of-memory scenarios by ensuring the node has
enough resources to restore a container before allowing it to happen. If the
node does not have enough capacity, it will evict the requesting pod and forward
requests to the new one as soon as it's available.

* **`-capacity-request`** (default `false`, component `installer`): Enables the
  shim to make a capacity request before restoring a container to ensure the
  node has enough resources. If the node does not have enough capacity, it will
  evict the pod and forward requests to the new one as soon as it's available.
* **`-capacity-eviction-threshold`** (default `1.0`, component `manager`): The
  memory threshold ratio when capacity eviction starts. Values above `1.0` allow
  intentional overprovisioning.
* **`-capacity-system-memory`** (default `false`, component `manager`): Uses
  system memory usage instead of individual pod memory requests for capacity
  tracking.
* **`-capacity-eviction-timeout`** (default `1m`, component `manager`): How long
  to wait for a pod eviction operation to complete before timing out.
* **`-deny-deletion-restore`** (default `false`, component `manager`): Denies
  capacity requests of containers whose pod is already being deleted. Requests
  are forwarded to the new pod as soon as it's available instead of restoring
  the container on the old one. Requires `-capacity-request`.

### Migration Settings

* **`-pages-transfer-timeout`** (default `5m`, component `manager`): How long to
  wait for memory pages transfer during live migration.
* **`-migration-servers-timeout`** (default `10s`, component `manager`): How long
  to wait for target migration servers to start.
* **`-migration-claim-timeout`** (default `10s`, component `manager`): How long
  to wait for a migration task to be claimed by the controller. Pods without a
  target will be in `Terminating` state for the duration of this timeout.
* **`-migration-ready-timeout`** (default `5m`, component `manager`): How long to
  wait for the target pod to reach the ready-for-restoring state.
* **`-auto-gc-migrations`** (default `true`, component `manager`): Automatically
  garbage collects migration resources when the owning pod is deleted.

### Reuseport Activator (Experimental)

This enables a completely new activator which handles traffic to the container
purely in the kernel and requires no userspace proxying. See [the architecture
document](../architecture/reuseport.md) for more details on how this works.

> [!WARNING]
> Requires Linux kernel 6.6 or later. Eventually this aims to be the default
> activator but until then proceed with caution as this has not yet been tested
> on a large variety of systems.

* **`-reuseport-activator`** (default `false`, component `installer`): Enables
  the new reuseport activator.

### CRIU kernel feature cache

CRIU probes the kernel on every dump and restore unless it can load a cache
file, and it only writes that cache to a tmpfs. The image builds CRIU with
`RUNDIR=/dev/shm/zeropod` for this reason (`CRIU_RUNDIR` build argument). The
shim creates that directory root-only, because CRIU does not check who owns the
cache file and `/dev/shm` itself is world writable. On a test node
where `/run` was ext4, this took the CRIU part of a MariaDB wake from 95-112 ms
to 67-79 ms, and the first reply from 122-135 ms to 91-106 ms. If your nodes
already have a tmpfs `/run`, the cache already works there and this changes
nothing. Check with `ls /run/criu.kdat` on a node that has woken a container.

### Compressed snapshots

The installer flag `-criu-compress` makes CRIU compress the memory pages of
a checkpoint with LZ4, skip pages that are all zeros and restore them with
several threads (`compress`, `compress-acceleration`, `decompress-threads 0`
in `/etc/criu/default.conf`). It is off by default. It needs the CRIU build of
this project (it is built with LZ4).

`-criu-compress-acceleration` (default 16) trades compression ratio for dump
speed. 1 compresses best but the dump of a MySQL took about 30 ms longer than
without compression on a test node. 16 and higher dumped as fast as no
compression at all.

Measured on a test node (virtual disk, 4 CPUs, MySQL with 5000 rows, three
cycles each, wake from page cache):

| setting | snapshot | dump | CRIU restore as seen by the shim |
|---|---|---|---|
| off | 184 MiB | 232, 235, 288 ms | 147, 173, 200 ms |
| acceleration 1 | 9 MiB | 246, 279, 315 ms | 133, 100, 134 ms |
| acceleration 16 | 11 MiB | 221, 273, 256 ms | 149, 109, 128 ms |

It is not a win for every workload. The same setting (acceleration 16) on other
databases, four cycles each, warm wakes in first reply time: Postgres 90-112 ms
against 64-67 ms without compression (and a dump of 140-158 ms against 103-127
ms), MariaDB 94-126 ms against 88-110 ms, Valkey 58-74 ms against 69-93 ms. Data
was intact in all of them. Small snapshots do not gain from compression and
pay for the extra work, so it pays off for databases with a large resident
memory like MySQL, and should stay off for small Postgres or Valkey pods. The
setting is per node, not per pod, so enable it on nodes that run the large ones.

The disk was not a real SSD or NVMe, the spread between runs is large and the
numbers show the trend, not exact gains. A smaller snapshot also reads faster
from a slow disk when it is not in the page cache, which this test did not
measure. Try it on one node first.

## Source address of the connection that wakes a container

The connection that wakes a scaled down container is accepted by the shim and
proxied to the restored process. With the default activator the shim connects
from the pod's own IP address, so the application sees a non-loopback client.
Rules that trust `127.0.0.1` (for example `host all all 127.0.0.1/32 trust` in
Postgres) do not apply to it. Clients that really connect from localhost keep
a loopback source. If the application does not accept connections on the pod
IP (it only listens on loopback), the shim falls back to loopback after one
second.

The original client address is not preserved. Do not rely on client address
rules for the first connection after a wake up. The reuseport activator still
connects from localhost.

### Quiet ports

`zeropod.ctrox.dev/quiet-ports: "8000"` marks ports used by a controller that only checks on the container, such as
the CloudNativePG instance manager. A connection to one wakes the container for 5 seconds without reporting it as
running, so the pod is not resized. A client on another port turns it into a normal wake. The legacy activator only.

### Waiting for capacity

With `-capacity-request`, `-capacity-wait=20s` makes a restore on a full node wait for room. After the wait a pod
with volumes is restored anyway and any other pod is evicted. Keep it well under two minutes.
