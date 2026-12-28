# KubeSilicon

Your Mac's virtual machines and its GPU, as Kubernetes objects:

- **`SiliconVM`**: a Linux VM on Apple Silicon, declared and managed the way KubeVirt does it on Linux.
- **`SiliconJob`**: a Python script that runs natively on the Mac with the Apple GPU (PyTorch MPS or MLX), so a Kubeflow Pipelines step can train on it. See [GPU jobs](#gpu-jobs-siliconjob) and [benchmarks](docs/benchmarks.md).

Not sure it is what you need? See [Alternatives](#alternatives).

[KubeVirt](https://kubevirt.io) needs KVM, which does not exist on macOS. KubeSilicon replaces the KVM layer with Apple's [`Virtualization.framework`](https://developer.apple.com/documentation/virtualization): you declare a `SiliconVM`, a daemon on the Mac boots it, and pods in your local cluster (kind, for example) can reach it over the network.

> **Status: early.** It works end to end on one Mac with kind on Docker Desktop (see [docs/validation.md](docs/validation.md)). The API is `v1` in name only and will change. Not production software.

https://github.com/user-attachments/assets/a0dd7642-8db3-4625-8520-1b3d0d13762c

## How it works

```
 kind (Docker Desktop VM)              macOS host
 ┌──────────────────────┐              ┌────────────────────────────────────┐
 │ SiliconVM objects    │◄─ API watch ─┤ kubesilicond                        │
 │ (CRD kubesilicon.io) │── status ───►│   download + convert image          │
 │                      │              │   cloud-init ISO                    │
 │ pod ──────── ping/ssh ─────────────►│   Virtualization.framework  ──► VM  │
 └──────────────────────┘              └────────────────────────────────────┘
```

`kubesilicond` runs on the Mac, outside the cluster, watches `SiliconVM` objects and starts one VM for each, in its own detached process. It writes `status.phase` and `status.ip` back and publishes a headless Service, so pods reach the VM by IP or, while it is `Ready`, by name (`<name>.<namespace>.svc`).

## Quick start

Requirements: Apple Silicon Mac, macOS 13 or newer, Go, `qemu-img` (`brew install qemu`), a running kind cluster, `kubectl`.

```sh
make install CTX=kind-<your-cluster>    # build, install the CRD, start the daemon at login
```

`CTX` is required on purpose, so the daemon never acts on the wrong cluster. Undo with `make uninstall`.

Without Go or a clone: releases from v0.6.0 on carry the binaries. This runs the daemon in the terminal, not at login:

<!-- x-release-please-start-version -->
```sh
V=v0.6.0
URL=https://github.com/Matheus-Thurler/KubeSilicon/releases/download/$V
mkdir -p ~/.local/bin && curl -fsSL $URL/kubesilicon-$V-darwin-arm64.tar.gz | tar -xz -C ~/.local/bin kubesilicond kubesilicon
kubectl --context kind-<your-cluster> apply -f $URL/crds.yaml
~/.local/bin/kubesilicond -context kind-<your-cluster>
```
<!-- x-release-please-end -->

They are signed ad hoc and not notarized, so macOS blocks a copy downloaded with a browser; use `curl`.

Or with Homebrew, which also installs `qemu` and `uv`; the CRDs are still applied as above:

```sh
brew tap matheus-thurler/tap
brew trust --formula matheus-thurler/tap/kubesilicon
brew install matheus-thurler/tap/kubesilicon
```

In another terminal:

```yaml
# vm.yaml
apiVersion: kubesilicon.io/v1
kind: SiliconVM
metadata: { name: demo }
spec:
  cpu: 2
  memory: 2Gi
  disk:
    source: https://cloud-images.ubuntu.com/releases/noble/release/ubuntu-24.04-server-cloudimg-arm64.img
    size: 10Gi
  cloudInit:
    userData: |
      #cloud-config
      users:
        - name: ubuntu
          sudo: ALL=(ALL) NOPASSWD:ALL
          ssh_authorized_keys: [ssh-ed25519 AAAA... you@host]
```

```sh
kubectl apply -f vm.yaml
kubectl get svm -w          # Provisioning -> Starting -> Running, with IP and Ready
kubectl wait --for=condition=Ready svm/demo --timeout=5m    # the guest answers on port 22
make bin/kubesilicon        # the client
./bin/kubesilicon -context kind-<your-cluster> ssh demo
# from a pod: ping/ssh demo.kubesilicon.svc (namespace of the SiliconVM)
./bin/kubesilicon -context kind-<your-cluster> stop demo       # also start, restart; stop keeps the disk
kubectl delete svm demo     # stops the VM and removes its disk
```

### Readiness, restarts and nested virtualization

| Field | Default | Meaning |
|---|---|---|
| `spec.restartPolicy` | `Never` | `OnFailure` starts the VM again when it dies (crash, killed process). `Always` also after the guest shuts itself down. The delay doubles from 10 s to 5 min; `status.restartCount` counts, and `running: false` resets it |
| `spec.readinessPort` | `22` | The `Ready` condition is True while the guest accepts TCP connections on it. The DNS name resolves only while the VM is `Ready`, so set this for a guest without ssh |
| `spec.nestedVirtualization` | `false` | The guest gets `/dev/kvm`, so it can run its own VMs. M3 or newer, macOS 15 or newer. Applies when the VM starts |

Stopping `kubesilicond` does **not** stop the VMs. Stop a VM with `running: false`. When the daemon starts again it picks the running VMs back up, and a VM that ended in the meantime and recorded how (guest shutdown or framework error) gets its `restartPolicy` applied. A launcher killed while the daemon was down leaves no record and is started again. Only one daemon runs per state directory: a second one exits with `another kubesilicond is running`.

## GPU jobs (SiliconJob)

A Linux guest cannot reach the Mac GPU, so GPU work runs natively on macOS. A `SiliconJob` runs a Python script in its own `uv` venv, inside a `sandbox-exec` profile (see [What a job can touch](#what-a-job-can-touch)), with PyTorch MPS or MLX. Jobs start in creation order. A job that declares `memory` runs next to others; one that does not runs alone (see [Parallel jobs](#parallel-jobs)).

```yaml
apiVersion: kubesilicon.io/v1
kind: SiliconJob
metadata: { name: train }
spec:
  dependencies: [torch]          # binary wheels only
  timeoutSeconds: 3600
  memory: 6Gi                    # optional: lets the job share the GPU, and is its limit
  inputs:  [{ url: "https://.../data.csv", path: data.csv }]      # GET before the job
  outputs: [{ url: "https://.../model.pt?X-Amz-...", path: model.pt }]  # PUT after (presigned)
  script: |
    import torch
    print(torch.backends.mps.is_available())
```

```sh
kubectl get sjob -w
kubesilicon -context kind-<cluster> logs train
kubectl patch sjob train --type=merge -p '{"spec":{"running":false}}'   # cancel
hack/e2e-job.sh kind-<cluster>                                          # end-to-end test
```

Besides `phase`, `message`, `logTail` and `attempts`, `status` has `startTime` (when the job went Running), `completionTime` (when it ended) and `exitCode` (the script's, when it has one).

### What a job can touch

| Allowed | Denied |
|---|---|
| Read and write its work and temporary directories, the Metal shader caches | Writing anywhere else |
| Its Python environment, system files | Reading your home directory, `/tmp`, your per-user temporary directory, `/Volumes`, other terminals |
| The IP network, including `localhost` services | Unix sockets outside its own directories (Docker, ssh-agent) |
| Signals to its own processes | Signals to other processes, `open`, Apple events, `launchctl submit`, preferences, the pasteboard |

This limits what a buggy or careless script can reach. It is **not** a security boundary against hostile code: `sandbox-exec` is deprecated by Apple, everything not listed is allowed, and the network is open. Do not run code you do not trust. Two gaps to know about:

- A job can read the arguments and the environment of your other processes, so a token exported in a shell is visible to it. No `sandbox-exec` rule covers this; a dedicated macOS user does.
- When a job ends, its process group is killed. A process that started its own session (`setsid`) survives, still inside the sandbox.

When a job ends, its Python environment is removed. Its log and work directory stay on the Mac until the object is deleted.

A job needs `script` or `command`, and only `spec.running` can change after it is created: to run something else, create a new job.

### Parallel jobs

The Apple GPU has no partitions. What runs out is the unified memory, which the GPU shares with the CPU and with your desktop. So the queue is about memory:

- A job with `spec.memory` starts when that much is available right now: what macOS reports as available, minus what the running jobs declared and have not used yet, minus a reserve (10% of the RAM, at least 2Gi; `kubesilicond -memory-reserve` changes it). Nothing is configured per Mac: a bigger or an idle Mac runs more jobs at once.
- The runner measures the job (CPU and GPU memory together) every 2 s and kills it when it uses more than `spec.memory`: `Failed`, "memory limit exceeded". The peak is written at the end of the job log, so you can size the next run.
- A job without `spec.memory` runs alone, as before, with no limit.
- Jobs start in creation order, so a big job is not starved by small ones behind it.

Running jobs together does not make the GPU faster. Measured on an M5 Pro with MLX (one 6 s run each): four small MLP trainings at once did 1.8x the total work of one, because one small job leaves the GPU mostly idle; four 4096x4096 matmul loops at once did 0.85x, because one already fills it.

### MLX

`kubectl apply -f examples/mlx-matmul.yaml` runs the same job with MLX. Measured on an M5 Pro (one run, float32 4096x4096 matmul, inside the sandbox):

| | per matmul | TFLOPS |
|---|---|---|
| GPU (Metal) | 8.2 ms | 16.7 |
| CPU | 69 ms | 2.0 |

`examples/bench-cnn.yaml` trains the same small CNN (2 conv layers, Fashion-MNIST, 5 epochs, same seed) on both devices. One run on an M5 Pro, with the kind cluster running at the same time and the job at `nice 10`:

| | 5 epochs | test accuracy |
|---|---|---|
| MPS | 7.7 s | 0.9008 |
| CPU | 40.5 s | 0.9007 |

About 5x faster on the GPU, same accuracy. The small MLP in the pipeline example is too small to tell the two apart. For three more benchmarks each on PyTorch and MLX (median of 5, with the cases where the CPU wins), see [docs/benchmarks.md](docs/benchmarks.md).

### With Kubeflow Pipelines

```sh
hack/kind-kubeflow.sh                       # kind (k8s 1.34) + cert-manager + KFP 2.18 + CRDs + RBAC; needs Docker with 12 GB
make install CTX=kind-kubeflow              # start the daemon (skip if it is already installed for this cluster)
python examples/kubeflow/pipeline.py        # needs `pip install kfp`; writes train_on_mac_gpu.yaml
kubectl --context kind-kubeflow -n kubeflow port-forward svc/ml-pipeline-ui 8080:80   # upload the YAML at http://localhost:8080
```

The `silicon_job` component in `examples/kubeflow/pipeline.py` creates a `SiliconJob` and waits for it; the job log appears in the step log, up to the last 4 KiB kept in `status.logTail`; past that the step says it is truncated and `kubesilicon logs NAME` on the Mac shows the rest. Jobs survive a daemon restart and are retried if the Mac reboots (`backoffLimit`). To run this beyond a laptop lab, read [docs/production.md](docs/production.md). Needs [`uv`](https://docs.astral.sh/uv/). See [docs/design.md](docs/design.md).

### Training example: Fashion-MNIST

`examples/kubeflow/fashion.py` is a 4-step pipeline: `prepare_data` (pod) puts the dataset in the KFP SeaweedFS, `presign` (pod) creates the presigned URLs, `silicon_job` trains on the Mac GPU (PyTorch MPS) and `evaluate` (pod) scores the model on CPU. The Mac job gets its data and returns the model through presigned URLs (`inputs` / `outputs` of the `SiliconJob`).

```sh
kubectl -n kubeflow port-forward svc/seaweedfs 8333:8333     # the Mac reaches the bucket here
python examples/kubeflow/fashion.py                           # needs `pip install kfp kfp-kubernetes boto3`; writes fashion.yaml
```

Upload `fashion.yaml` in the KFP UI. Measured on an M5 Pro with Docker Desktop (5 epochs, 784-256-10 MLP): trained in 1.4 s on `mps`, test accuracy 0.8645 (the same number the training reported, so the artifacts round-trip intact).

## Start at login

`make install` copies the daemon to `~/.kubesilicon/bin` and loads a LaunchAgent. `make uninstall` removes the agent; running VMs keep running. launchd restarts the daemon if it dies. After a real Mac reboot the daemon is back at login and waits for the API server, so with kind on Docker Desktop turn on "Start Docker Desktop when you sign in"; nothing else needs a manual start. The daemon's log is `~/.kubesilicon/kubesilicond.log`. Objects deleted while the daemon was down are cleaned up the next time it starts (their VM is shut down and its directory removed).

The state directory belongs to one cluster. If you recreate the kind cluster or point the daemon at another one, it refuses to start while VMs or jobs of the old cluster are there, instead of deleting their disks. The error says how to go on: another `-root`, or a command that gives the directory to the new cluster **and deletes the old disks and results**.

## Client

```sh
export KUBESILICON_CONTEXT=kind-<your-cluster>     # or pass -context; there is no default on purpose
kubesilicon ip demo                  # print the VM IP
kubesilicon ssh demo                 # ssh as ubuntu; extra ssh args after --, user with -l
kubesilicon ssh demo -- uname -a
kubesilicon console demo             # serial console, leave with Ctrl-]
kubesilicon -version                 # kubesilicond has it too
```

`console` needs a user with a password (cloud-init `plain_text_passwd` and `lock_passwd: false`). It is mostly for debugging boot problems; use `ssh` otherwise. The client calls `kubectl` for the lookup, so `kubectl` must be on the PATH. Host keys are not checked, because VM IPs get reused on a local lab.

Serial output is also written to `~/.kubesilicon/vms/<namespace>_<name>/console.log`.

## What works and what does not

| Works | Not yet |
|---|---|
| Linux ARM64 guests, EFI boot, cloud images | macOS guests |
| cloud-init (NoCloud ISO), `kubesilicon` client (`ip`, `ssh`, `console`) | Windowed or VNC console |
| start, stop, restart (ACPI, then forced), delete with finalizer | Run strategies other than `restartPolicy` |
| `Ready` condition, `restartPolicy`, nested virtualization (`/dev/kvm` in the guest) | Probes other than a TCP port |
| Disk reuse across stop/start, qcow2 to raw conversion | Multiple Macs as nodes |
| Pods reach the VM over NAT, by IP or DNS name | Live migration, hotplug, snapshots, GPU |
| One process per VM: the daemon can stop, restart or crash and VMs keep running | |
| Start at login (LaunchAgent), orphan cleanup | |

Limits that come from Apple's framework: no live migration, no graphical console without a window. See [docs/design.md](docs/design.md) for the mapping to KubeVirt and the roadmap.

## Alternatives

KubeSilicon is for one Mac next to a local cluster, when you want Linux VMs, GPU batch jobs or both from the same `kubectl`. Other projects fit other needs better (checked in December 2026):

| You want | Look at |
|---|---|
| VMs on Linux nodes, in production | [KubeVirt](https://kubevirt.io). It needs KVM |
| **macOS** guests as pods, such as CI runners on several Macs | [macOS-vz-kubelet](https://github.com/agoda-com/macOS-vz-kubelet), which makes the Mac a node |
| To **serve** LLMs from Macs and other GPUs | [LLMKube](https://github.com/defilantech/LLMKube), which runs `llama-server` or `mlx-server` natively on the Mac |
| Python tasks on the Mac GPU, with Flyte as the orchestrator | [Flyte devbox](https://www.union.ai/docs/v2/flyte/user-guide/get-started/run-modes/running-devbox/) with `--apple-silicon`. Its docs say that code runs outside any sandbox |
| A Linux VM and no Kubernetes | [Lima](https://lima-vm.io) |

What `SiliconJob` adds to a script you start by hand: a queue that starts jobs when their memory fits, a memory limit and a timeout per job, a sandbox against mistakes, retries after a reboot, and a status a pipeline can wait for.

## Development

```sh
make test              # unit tests
hack/e2e.sh            # full VM cycle; needs a context named "kubesilicon" with namespace "kubesilicon"
hack/e2e-job.sh <context> # SiliconJob cycle; needs a running kubesilicond
```

Contributions are welcome, see [CONTRIBUTING.md](CONTRIBUTING.md).

## Articles

Write-ups with the reasoning and the measurements behind each release (also in Portuguese on the same site):

- [KubeVirt does not run on Apple Silicon, so I built KubeSilicon](https://matheusthurler.com.br/posts/kubevirt-on-apple-silicon-kubesilicon/): why KubeSilicon exists and how a `SiliconVM` boots.
- [Training on the Mac GPU from Kubeflow Pipelines](https://matheusthurler.com.br/posts/kubeflow-pipelines-apple-silicon-gpu-kubesilicon/): `SiliconJob`, the Fashion-MNIST pipeline and the GPU vs CPU benchmarks (v0.3).
- [Running GPU jobs in parallel on one Mac](https://matheusthurler.com.br/posts/parallel-gpu-jobs-mac-kubesilicon/): the memory-based queue and the per-job limit (v0.4).
- [Running is not Ready: KubeVirt ideas for VMs on a Mac](https://matheusthurler.com.br/posts/kubevirt-ideas-vm-readiness-kubesilicon/): the `Ready` condition, `restartPolicy` and the tighter job sandbox (v0.5).
- [Two daemons, one disk: the bugs that show up after day one](https://matheusthurler.com.br/posts/two-daemons-one-disk-kubesilicon/): the daemon lock, restarts after a daemon restart, status, DNS and socket path fixes (v0.5.1).

## Sponsor

If KubeSilicon is useful to you, you can support its development through [GitHub Sponsors](https://github.com/sponsors/Matheus-Thurler).

## Disclaimer

KubeSilicon is an independent project. It is not affiliated with or endorsed by Apple Inc. or the KubeVirt project. Apple, Mac, macOS and Apple Silicon are trademarks of Apple Inc. Running macOS guests is subject to Apple's license terms; this project only runs Linux guests.

## License

Apache License 2.0. See [LICENSE](LICENSE).
