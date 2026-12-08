# energon

A home-lab AI job queue. You submit jobs in a web UI; a central **hub** hands them
to **workers** on the GPU machines around the house, but only while nobody is
using those machines. When someone sits down, the job freezes at once, and if
they stay, it goes back in the queue for another idle machine.

```
  browser ──► energon-hub (Go, SQLite, htmx) ◄── HTTP pull ── energon-worker (Linux: podman + CDI)
               queue · logs · results                └─ HTTP pull ── energon-worker (Windows: Docker Desktop)
```

- **Pull model.** Workers poll the hub (long-poll); the hub never connects to a
  worker, so workers need no open ports. All traffic is HTTP to one hub port.
- **Jobs are containers.** Each sees `/in` (uploaded files, read-only), `/out`
  (everything left here comes back to the hub) and `/cache` (per worker, kept
  between jobs: model downloads, compiled CUDA kernels).
- **Job kinds in the UI:** *LLM prompt* (stock Ollama image, any library model),
  *Image generation* (diffusers image in `images/imagegen`), and *Any container*
  (image + command + env + files).

## Idle detection

A worker takes a job only after nobody has used the machine for `min_idle` (5 min).

| Signal | Linux | Windows |
|---|---|---|
| Keyboard/mouse idle | GNOME's idle monitor over D-Bus (exact, to the ms) for the worker's own desktop session | `GetLastInputInfo` |
| Other sessions | logind: SSH, consoles, other users' desktops (`IdleHint`; locked sessions count as away) | another user signed in at the console (fast user switching) counts as busy |
| Full-screen game / video | (desktop inhibits idle) | `SHQueryUserNotificationState`: full-screen D3D, full-screen app, presentation mode |
| Busy programs | `busy_processes` (from `/proc/*/comm`) | `busy_processes` (`.exe` names) |
| GPU in use by something else | `busy_gpu_util` % (only checked when no job is running) | same |
| Owner override | `energon-worker hold` / `release` (hold file); hub-side **Drain** per worker | same |

While a job runs, input in the last `active_within` (15 s) **freezes** it
(`podman/docker pause`: CPU released at once). It **resumes** once the user has
been away for `resume_after` (1 min). If it stays frozen for `grace` (2 min) it is
**stopped and requeued** so the VRAM is freed for the user. A requeued job starts over
on the next idle worker; long training jobs should checkpoint into `/out` or `/cache`.

Check what a machine's detector sees with `energon-worker status`.

## Build

```sh
scripts/build.sh            # vet, test, build bin/energon-hub, bin/energon-worker, bin/energon-worker.exe
                            # (uses the golang container if Go is not installed)
podman build -t localhost/energon-hub:latest -f Containerfile .                  # hub image (also serves worker downloads)
podman build -t localhost/energon-imagegen:latest images/imagegen                # on each GPU worker, for image jobs
```

## Run the hub

Rootless Quadlet: see the comments in `deploy/podman/energon-hub.container`
(port 8090). Set `ENERGON_UI_PASSWORD` (UI login) and `ENERGON_SECRET` (keeps
sessions across restarts). The hub image serves `/downloads/energon-worker.exe`,
`/downloads/energon-worker-linux-amd64` and `/downloads/install-worker.ps1`.

Add a worker on the **Workers** page (or `energon-hub -data DIR worker add NAME`);
the token is shown once.

## Run a worker

**Linux (Fedora/RHEL, NVIDIA):** needs podman and the NVIDIA CDI spec
(`nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml`). Install the binary to
`~/.local/bin`, write `~/.config/energon/worker.conf` (see `worker.conf.example`),
and enable `deploy/systemd/energon-worker.service` as a **user** service (so it
can read GNOME's idle time). `loginctl enable-linger` keeps it working at the
login screen, where the machine counts as idle.

**Windows:** install Docker Desktop (WSL 2 backend, start at sign-in), then in
the user's own PowerShell:

```powershell
iwr http://HUB:8090/downloads/install-worker.ps1 -OutFile install-worker.ps1
powershell -ExecutionPolicy Bypass -File .\install-worker.ps1 -HubUrl http://HUB:8090 -Token TOKEN
```

It runs as a hidden logon task in that user's session. On a shared family PC,
install it for the account that is signed in most; other accounts signing in
make the machine busy.

## Security notes

- Jobs run arbitrary containers on household machines: only trusted people
  should reach the UI. Set a UI password; keep the hub on the LAN (or behind
  OpenShift OAuth later).
- Worker tokens are stored hashed; a token only lets a worker lease jobs and
  report on jobs it holds.
- Job results are served with `Content-Security-Policy: sandbox`, so an HTML
  result cannot run script in the hub's origin.
- On Linux, jobs run under rootless podman as the worker's user with SELinux
  labels disabled for the container (`--security-opt=label=disable`, as NVIDIA's
  CDI docs recommend).

## Testing

`go test ./...` covers leasing and requeueing, stale attempts, tar safety,
config parsing and the parsers. `test/windows-vm/` builds a Windows 11 VM on
the Linux host for testing the Windows worker without a GPU.
