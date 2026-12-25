# container-from-scratch

A minimal container runtime written in Go, built to understand what Docker
actually does under the hood. No container libraries, no image registry, no
daemon. Just the Linux kernel primitives Docker is built on: namespaces,
cgroups, and pivot_root, wired together by hand.

## What this is

Docker looks like magic until you take it apart. This project takes it
apart, one kernel mechanism at a time:

- Process isolation via PID namespaces
- Filesystem isolation via mount namespaces and a private `/proc`
- Hostname isolation via UTS namespaces
- Network isolation via network namespaces
- Shared memory and message queue isolation via IPC namespaces
- A private root filesystem via `pivot_root`, with a minimal `/dev`
- Memory, CPU, and process-count limits via cgroups v2
- Copy-on-write layering via OverlayFS
- Zombie reaping and signal forwarding, running as PID 1

## Requirements

- Linux 5.14 or later with cgroups v2 (the unified hierarchy). Most modern
  distros ship this by default.
- Root. Namespaces, mounts and cgroups require it.
- Go, in the version named in `go.mod` or later.
- `busybox-static`, for building a minimal root filesystem to run inside
  the container.

## Quick start

```bash
sudo apt install busybox-static

make build rootfs
sudo ./container-from-scratch ./layers
```

That drops you into a shell inside the container. Without `make`, the same
steps are:

```bash
go build -o container-from-scratch .
bash scripts/setup-rootfs.sh ./layers
```

The setup script copies busybox into `layers/lower` and links the usual
commands to it. Set `BUSYBOX=/path/to/busybox` to use a specific binary.

## Usage

```
container-from-scratch [flags] <layers-dir> [cmd [args...]]
```

```bash
sudo ./container-from-scratch ./layers /bin/ls /
sudo ./container-from-scratch -memory 100m -cpus 0.5 ./layers /bin/sh
```

| Flag        | Default     | Meaning                                                                |
| ----------- | ----------- | ---------------------------------------------------------------------- |
| `-memory`   | `20m`       | Memory limit in bytes, or with a `k`, `m` or `g` suffix, at least `4m` |
| `-cpus`     | `0.1`       | CPU limit in cores                                                     |
| `-pids`     | `64`        | Limit on processes and threads, at least 16                            |
| `-hostname` | `container` | Hostname inside the container                                          |
| `-v`        | off         | Print setup progress to stderr                                         |

For the three limits, `0` means unlimited.

The exit code is that of the command, or `128 + n` if signal `n` killed it.
Failures of the runtime itself use the same codes as Docker:

| Code  | Meaning                           |
| ----- | --------------------------------- |
| `2`   | Invalid command line              |
| `125` | The container could not be set up |
| `126` | The command is not executable     |
| `127` | The command was not found         |

## Things to try

Inside the container:

- `ps` shows only the container's processes. PID 1 is the runtime's own
  init, and your shell is its child.
- `hostname` reports a name independent of the host.
- `ls /` shows only the layered root filesystem, not the host's.
- `ip addr` shows only a loopback interface, and it starts down.
- `env` shows a small fixed environment. Nothing leaks in from the host.
- `echo hi > /file`, then look in `layers/upper` on the host. The write
  landed there, and `layers/lower` is untouched.
- `x=a; while true; do x=$x$x; done` hits the memory limit and gets
  OOM-killed.
- `while true; do :; done` is throttled to 10 percent of one core. Watch
  it with `top` on the host.

## How it works

The binary runs twice. The first copy, the launcher, stays on the host. It
creates a cgroup, writes the limits into it, and re-executes itself through
`/proc/self/exe` with `CLONE_NEWPID`, `CLONE_NEWNS`, `CLONE_NEWUTS`,
`CLONE_NEWNET` and `CLONE_NEWIPC`. The child is also cloned straight into
the cgroup (`CLONE_INTO_CGROUP`). Starting it first and moving it
afterwards would leave a moment in which it runs without limits.

The second copy is born into the new namespaces as PID 1. It then:

1. Unshares the cgroup namespace, hiding the host's cgroup paths
2. Sets the container's hostname
3. Makes its mount table private, so nothing it mounts leaks back to the
   host
4. Mounts an OverlayFS combining the read-only base layer with a writable
   layer
5. Mounts a fresh `/proc` for its own PID namespace, and a small `/dev`
   with a few harmless devices bind mounted from the host
6. Calls `pivot_root` into that merged view and unmounts the old root
7. Starts the target command as a child rather than exec'ing into it, so
   it can stay PID 1

PID 1 has duties that ordinary programs do not expect. It adopts every
orphaned process and has to reap it, and the kernel ignores signals sent to
it that it has no handler for. So this init reaps zombies and passes
`SIGTERM`, `SIGINT`, `SIGQUIT` and `SIGHUP` on to the command. When the
command exits, init exits with its code, and the kernel kills whatever is
left in the namespace. The launcher then removes the cgroup.

If the launcher itself is killed with `SIGKILL`, a parent death signal takes
the container down with it. Only an empty cgroup directory named
`/sys/fs/cgroup/container-from-scratch-<pid>` stays behind, which `rmdir`
removes.

## Development

```bash
make test   # unit tests, no root needed
make e2e    # end-to-end tests against the real kernel, uses sudo
make lint   # gofmt, go vet, golangci-lint, shellcheck
make help   # everything else
```

The end-to-end tests run containers for real and check isolation, limits,
exit codes, signals and cleanup. They work on a temporary copy of the base
layer, so your own `layers/upper` is left alone. CI runs the unit and
end-to-end tests on every pull request.

## What is deliberately out of scope

This is a learning project, not a Docker replacement. Left out on purpose:

- Image registries or pulling images. You build the root filesystem
  yourself.
- A long-running daemon or REST API. This runs one container and exits.
- Real bridge networking and iptables NAT. The network namespace is
  isolated and stays that way.
- User namespaces, capability dropping and seccomp. Root in the container
  is real root on the host's kernel. The read-only mounts over parts of
  `/proc` prevent accidents, not attacks. **Do not run untrusted code in
  this.**
- `/sys`, `/dev/pts` and `/dev/shm`. Programs that need them will not work.

## Project structure

```
container.go     entry point and launcher: clone, wait, clean up
cli.go           flags and argument parsing
cgroup.go        creating, applying and removing the resource limits
init.go          PID 1 inside the container: start, reap, forward signals
rootfs.go        overlay, /proc, /dev and pivot_root
*_test.go        unit tests
scripts/
  setup-rootfs.sh  builds the layers directory from busybox
  e2e.sh           end-to-end tests
layers/          generated at setup time, not committed
  lower/         read-only base filesystem
  upper/         container writes land here
  work/          OverlayFS internal scratch space
  merged/        the combined view the container is pivoted into
```

One layers directory serves one container at a time. To run several, give
each its own.
