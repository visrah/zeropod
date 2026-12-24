#!/bin/bash
# Compares two CRIU binaries with bare runc: tmpfs content survives a
# checkpoint and restore in every old/new combination, and how long both take.
# Also restores a process tree with compressed memory images many times over,
# which needs the new binary's decompression threads to stay off its pids.
# usage (as root): hack/criu-verify.sh old-criu new-criu
set -euo pipefail
OLD=$(realpath "$1")
NEW=$(realpath "$2")
work=$(mktemp -d)
criu_conf=/etc/criu/default.conf
cleanup() {
	runc delete -f verify >/dev/null 2>&1 || true
	if [ -e "$work/default.conf" ]; then
		cp "$work/default.conf" "$criu_conf"
	elif [ -e "$work/no-conf" ]; then
		rm -f "$criu_conf"
	fi
	rm -rf "$work"
}
trap cleanup EXIT
mkdir -p /dev/shm/zeropod "$work/bin" "$work/bundle/rootfs/t"
cd "$work"
export PATH="$work/bin:$PATH"

cat >app.c <<'APP'
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
#include <sys/stat.h>
#include <sys/sysmacros.h>
static void file(const char *p, size_t n, int mode)
{
	int fd = open(p, O_WRONLY | O_CREAT, 0600);
	for (size_t i = 0; i < n; i++) {
		char c = 'a' + i % 23;
		if (write(fd, &c, 1) != 1)
			_exit(1);
	}
	if (fchown(fd, 12, 34) || fchmod(fd, mode))
		_exit(1);
	close(fd);
}
int main(void)
{
	struct timespec ts[2] = { { 1000000, 0 }, { 1234567, 890 } };
	const char *all[] = { "small", "ln", "chr", "d/deep", "d", "empty", "." };
	char name[200], sub[64] = "d/longdir_0123456789012345678901234567890123456789", path[320];
	int r = chdir("/t");
	umask(0);
	r |= mkdir("d", 02775) | chmod("d", 02775) | chown("d", 5, 6) | mkdir("d/deep", 01777) | mkdir("empty", 0);
	file("small", 1000, 0640);
	file("d/suid", 10, 04755);
	file("zero", 0, 0444);
	file("name with space \xc3\xa9", 3, 0600);
	memset(name, 'n', 180);
	name[180] = 0;
	file(name, 7, 0600);
	r |= mkdir(sub, 0755);
	snprintf(path, sizeof(path), "%s/%.170s", sub, name);
	file(path, 5, 0644);
	r |= symlink(path, "longlink") | symlink("d/suid", "ln") | symlink("/nonexistent", "dangling") | lchown("ln", 7, 8);
	r |= mknod("chr", S_IFCHR | 0622, makedev(1, 3)) | mknod("blk", S_IFBLK | 0600, makedev(7, 0)) | mkfifo("fifo", 0660);
	for (int i = 0; i < 7; i++)
		r |= utimensat(AT_FDCWD, all[i], ts, AT_SYMLINK_NOFOLLOW);
	r |= chown(".", 3, 4) | chmod(".", 01755);
	if (r)
		return 1;
	for (;;)
		pause();
}
APP
gcc -O2 -static app.c -o bundle/rootfs/app
cat >tree.c <<'APP'
#include <fcntl.h>
#include <stdio.h>
#include <unistd.h>
#include <sys/mman.h>
/* pid 1 with many children, each checking its own compressible memory */
static unsigned long hash(const unsigned long *p, size_t n)
{
	unsigned long x = 14695981039346656037UL;
	while (n--)
		x = (x ^ *p++) * 1099511628211UL;
	return x;
}
int main(void)
{
	for (int i = 0; i < 30; i++) {
		if (fork() == 0) {
			size_t size = 4 << 20;
			char *p = mmap(0, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
			char name[32];
			for (size_t o = 0; o < size; o += 64)
				sprintf(p + o, "child %d line %zu", i, o);
			unsigned long first = hash((void *)p, size / 8);
			snprintf(name, sizeof(name), "/sum.%d", i);
			for (;;) {
				if (hash((void *)p, size / 8) == first) {
					int fd = open(name, O_WRONLY | O_CREAT, 0644);
					close(fd);
				}
				usleep(100000);
			}
		}
	}
	for (;;)
		pause();
}
APP
gcc -O2 -static tree.c -o bundle/rootfs/tree
(cd bundle && runc spec)
python3 -I - <<'PY'
import json
c = json.load(open("bundle/config.json"))
c["process"].update(args=["/app"], terminal=False)
c["process"]["capabilities"] = {k: ["CAP_CHOWN", "CAP_MKNOD", "CAP_FOWNER", "CAP_DAC_OVERRIDE", "CAP_FSETID"]
                                for k in ("bounding", "effective", "permitted")}
c["root"]["readonly"] = False
c["linux"]["namespaces"] = [n for n in c["linux"]["namespaces"] if n["type"] != "network"]
c["mounts"].append({"destination": "/t", "type": "tmpfs", "source": "tmpfs", "options": ["rw", "size=4m", "mode=755"]})
json.dump(c, open("bundle/config.json", "w"))
PY

use() { ln -sf "$1" "$work/bin/criu"; }
start() {
	runc delete -f verify >/dev/null 2>&1 || true
	runc run -d --bundle bundle verify >/dev/null 2>&1 </dev/null
	sleep 0.5
}
dump() {
	rm -rf img log
	runc checkpoint --image-path "$work/img" --work-path "$work/log" verify </dev/null || {
		grep Error log/dump.log
		exit 1
	}
}
restore() {
	runc restore -d --image-path "$work/img" --work-path "$work/log" --bundle bundle verify </dev/null >/dev/null 2>&1 || {
		grep Error log/restore.log
		exit 1
	}
}
snapshot() {
	local pid
	pid=$(runc state verify | python3 -I -c 'import json,sys;print(json.load(sys.stdin)["pid"])')
	(
		cd "/proc/$pid/root/t"
		find . -printf '%p|%y|%m|%U|%G|%n|%l|%s|%T@\n' | sort
		find . \( -type c -o -type b \) -exec stat -c '%n %t:%T' {} + | sort
		find . -type f -exec sha1sum {} + | sort
	)
}

failed=0
for pair in "new new" "new old" "old new"; do
	read -r from to <<<"$pair"
	[ "$from" = new ] && use "$NEW" || use "$OLD"
	start
	snapshot >before
	dump
	for f in img/tmpfs*; do
		gzip -t "$f"
		tar -tzf "$f" >/dev/null
	done
	[ "$to" = new ] && use "$NEW" || use "$OLD"
	restore
	snapshot >after
	if diff before after; then
		echo "dumped by $from, restored by $to: identical ($(wc -l <before) lines)"
	else
		echo "dumped by $from, restored by $to: DIFFERENT"
		failed=1
	fi
done

# compression with automatic decompression threads, on a tree of processes
mkdir -p "$(dirname "$criu_conf")"
if [ -e "$criu_conf" ]; then cp "$criu_conf" "$work/default.conf"; else touch "$work/no-conf"; fi
printf 'compress\ndecompress-threads 0\n' >>"$criu_conf"
args() {
	python3 -I -c 'import json,sys;c=json.load(open("bundle/config.json"));c["process"]["args"]=[sys.argv[1]];json.dump(c,open("bundle/config.json","w"))' "$1"
}
args /tree
use "$NEW"
start
dump
bad=0
for _ in $(seq 30); do
	runc delete -f verify >/dev/null 2>&1 || true
	rm -f bundle/rootfs/sum.*
	ok=0
	if runc restore -d --image-path "$work/img" --work-path "$work/log" --bundle bundle verify </dev/null >/dev/null 2>&1; then
		for _ in $(seq 100); do
			[ "$(find bundle/rootfs -maxdepth 1 -name 'sum.*' | wc -l)" = 30 ] && ok=1 && break
			sleep 0.1
		done
	fi
	[ "$ok" = 1 ] || bad=$((bad + 1))
done
echo "compressed process tree: $bad of 30 restores failed or lost memory content"
[ "$bad" = 0 ] || failed=1
if [ -e "$work/default.conf" ]; then cp "$work/default.conf" "$criu_conf"; else rm -f "$criu_conf"; fi
args /app

# a big memory area: read by several threads when the CPU limit leaves room for
# them, on the old single path under a small limit, the same content both ways
cat >big.c <<'APP'
#include <fcntl.h>
#include <unistd.h>
#include <sys/mman.h>
int main(void)
{
	size_t n = (256UL << 20) / sizeof(unsigned long);
	unsigned long *p = mmap(0, n * sizeof(*p), PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	for (size_t i = 0; i < n; i++)
		p[i] = i * 2654435761UL;
	for (;;) {
		size_t i = 0;
		while (i < n && p[i] == i * 2654435761UL)
			i++;
		if (i == n)
			close(open("/big.ok", O_WRONLY | O_CREAT, 0644));
		usleep(100000);
	}
}
APP
gcc -O2 -static big.c -o bundle/rootfs/big
quota() {
	python3 -I -c 'import json,sys;c=json.load(open("bundle/config.json"));r=c["linux"].setdefault("resources",{});r.pop("cpu",None);q=int(sys.argv[1]);q and r.__setitem__("cpu",{"quota":q,"period":100000});json.dump(c,open("bundle/config.json","w"))' "$1"
}
args /big
use "$NEW"
quota 0
start
dump
check_big() {
	quota "$1"
	runc delete -f verify >/dev/null 2>&1 || true
	rm -f bundle/rootfs/big.ok
	runc restore -d --image-path "$work/img" --work-path "$work/log" --bundle bundle verify </dev/null >/dev/null 2>&1 || true
	for _ in $(seq 100); do
		[ -e bundle/rootfs/big.ok ] && break
		sleep 0.1
	done
	threaded=$(grep -c "Reading .* threads" "$work/log/restore.log" || true)
	if [ -e bundle/rootfs/big.ok ] && [ $((threaded > 0)) = "$2" ]; then
		echo "256M area, CPU quota $1: content intact, threaded=$2"
	else
		echo "256M area, CPU quota $1: DIFFERENT or threaded reads=$threaded, wanted $2"
		failed=1
	fi
}
[ "$(nproc)" -lt 2 ] || check_big 0 1
check_big 25000 0
check_big 150000 0
runc delete -f verify >/dev/null 2>&1 || true
quota 0
args /app

# the same without a pid namespace of its own, with bare criu inside a private
# one, where workers can't be kept above the image's ids and must not start
cat >nopidns.sh <<'CASE'
# usage: nopidns.sh criu: runs as pid 1 of a new pid namespace
set -e
mkdir -p img2
rm -f sum/* img2/*
echo 1000 >/proc/sys/kernel/ns_last_pid
setsid ./tree-host </dev/null >/dev/null 2>&1 &
sleep 2
root=$(pgrep -o -x -f ./tree-host)
"$1" dump -t "$root" -D "$PWD/img2" -o dump.log
bad=0
for i in $(seq 30); do
	rm -f sum/*
	# leaves the next free ids just below the image's
	echo $((root - 4 - i % 6)) >/proc/sys/kernel/ns_last_pid
	ok=0
	if "$1" restore -d -D "$PWD/img2" -o restore.log </dev/null >/dev/null 2>&1; then
		for _ in $(seq 100); do
			[ "$(find sum -name 'sum.*' | wc -l)" = 30 ] && ok=1 && break
			sleep 0.1
		done
		kill -9 -- "-$root"
		while wait -n 2>/dev/null || pgrep -x -f ./tree-host >/dev/null; do sleep 0.05; done
	fi
	[ "$ok" = 1 ] || bad=$((bad + 1))
done
echo "compressed process tree without a pid namespace: $bad of 30 restores failed or lost memory content"
[ "$bad" = 0 ]
CASE
mkdir -p sum
sed 's#"/sum.%d"#"sum/sum.%d"#' tree.c >tree-host.c
gcc -O2 tree-host.c -o tree-host
cat >reap.py <<'PY'
import os, subprocess, sys
main = subprocess.Popen(sys.argv[1:])
while True:
    pid, status = os.wait()
    if pid == main.pid:
        sys.exit(os.waitstatus_to_exitcode(status))
PY
printf 'compress\ndecompress-threads 0\n' >>"$criu_conf"
unshare --pid --fork --mount-proc python3 -I reap.py bash nopidns.sh "$(realpath "$NEW")" || failed=1
if [ -e "$work/default.conf" ]; then cp "$work/default.conf" "$criu_conf"; else rm -f "$criu_conf"; fi

: >times
for _ in 1 2 3 4; do
	for which in old new; do
		[ "$which" = new ] && use "$NEW" || use "$OLD"
		start
		for _ in $(seq 15); do
			t0=$(date +%s%N)
			dump
			t1=$(date +%s%N)
			restore
			t2=$(date +%s%N)
			echo "$which $((t1 - t0)) $((t2 - t1))" >>times
		done
	done
done
python3 -I - <<'PY'
import statistics
rows = [line.split() for line in open("times")]
for which in ("old", "new"):
    d = [int(r[1]) / 1e6 for r in rows if r[0] == which]
    s = [int(r[2]) / 1e6 for r in rows if r[0] == which]
    print(f"{which}: checkpoint median {statistics.median(d):.1f} ms, restore median {statistics.median(s):.1f} ms, n={len(d)}")
PY
exit $failed
