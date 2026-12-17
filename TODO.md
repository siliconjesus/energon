# energon task list

Status keys: `[ ]` to do, `[~]` in progress, `[!]` blocked, `[?]` idea (not committed to), `[x]` done, `[-]` dropped.

## Done (2026-12-08)
- [x] Hub: queue, leases with heartbeats and expiry, requeue on preemption or lost worker, cancel, run again, delete
- [x] Hub UI (htmx): queue and workers dashboard, new job (LLM / image / any container, file uploads), job page with live log and results gallery, workers page (add, drain, new token, remove)
- [x] Worker (Linux): GNOME idle monitor + logind, busy processes, GPU load, hold file; pause → resume or requeue after grace; podman + CDI
- [x] Worker (Windows): GetLastInputInfo, full-screen detection, other user at the console; Docker Desktop; logon-task installer (untested)
- [x] Tested on perceptor: CPU job with inputs and nested outputs; pause, resume and grace requeue; LLM job on the RTX 5060 Ti (CUDA JIT cache in /cache: 34 s → 1.4 s); SDXL-turbo images (0.5 s each once loaded)
- [x] Single sign-on (OIDC, Keycloak): energon-users / energon-admins, job owners, admin-only worker controls, break-glass password; tested with test/oidc/run.sh (2026-12-08)
- [x] Worker keeps the machine awake while a job runs (systemd-inhibit on Linux, caffeinate on macOS); with nobody logged in Linux needs the polkit rule from ansible-workstation's energon role (2026-12-17). Windows: SetThreadExecutionState still to do

## Next
- [x] Client API for programs (alphatrion first): client tokens with an image allowlist; submit (JSON or multipart with /in files), list, status with outputs, output files, log, cancel, delete; `energon-hub client add|token|rm|list`; unit tests + e2e on perceptor (alpine batch job, force_idle worker) (2026-12-13)
- [!] Keycloak (RHBK) in the lab, federated to IdM, then point the hub at it: playbook and hub settings written 2026-12-15 (homelab-infra keycloak.yml, ADR 0024; ansible-workstation energon_oidc_* vars); blocked on the registry.redhat.io service account (homelab-infra TODO → "Keycloak + energon single sign-on")
  - [ ] Family IdM accounts: homelab-infra idm-users.yml from inventory/idm-users.csv
  - [ ] Check whether Keycloak can change an expired IdM password at first login (else users set it in the IdM web UI first)
  - [ ] HTTPS for the hub (IdM certificate) so session cookies are Secure
- [~] Windows test VM on perceptor (`test/windows-vm/`): VM built (energon-win11); WSL 2 nested virt fix applied 2026-12-08
  - [ ] Open TCP 8090 from the libvirt zone to the host hub (runtime firewalld rule, needs sudo)
  - [x] Docker Desktop in the VM runs (2026-12-08, after dropping the Hyper-V enlightenments and using 1 socket x 4 cores)
  - [ ] Install with install-worker.ps1; test idle, full-screen, lock screen, fast user switching, hold/release with a CPU job
  - [ ] **Now, before the `clean` snapshot:** turn off OneDrive sync in the VM (it's signed in with the personal Microsoft account and synced personal files, tax forms included)
  - [ ] Debloat the VM further (remove preinstalled apps, Copilot, news/weather widgets, Outlook, etc.)
- [x] Hub home: rootless Quadlet on ironhide (VM on metroplex, port 8090) since 2026-12-14, from ansible-workstation's energon role; break-glass password set. Open to the Default, primary and lab networks since 2026-12-15 (the lab also needs a UDM rule)
- [?] Later home: OpenShift (devastator)
- [x] perceptor worker as a user service, from ansible-workstation's energon role (binary, config, unit, linger), since 2026-12-13
- [ ] Automate the Windows VM test (`test/windows-vm/e2e.sh`), ~5 min instead of 20+ by hand:
  - [ ] Read-only JSON API on the hub: `GET /api/v1/workers`, `GET /api/v1/jobs/{id}` (state, events) so tests stop scraping HTML fragments
  - [ ] Fast test worker.conf for the VM: min_idle 20s, active_within 5s, resume_after 15s, grace 40s, check_interval 2s
  - [ ] Input from the host: `virsh send-key energon-win11 KEY_SHIFT` (user present), `KEY_LEFTMETA KEY_L` (lock); unlock PIN via env var, never in the repo
  - [ ] QEMU guest agent: add the org.qemu.guest_agent.0 channel + install qemu-ga from virtio-win; use it for `docker ps -a`, worker.log, hold/release
  - [ ] libvirt snapshot `clean` once the VM is set up (Docker, worker, debloat, OneDrive off); revert before each run
  - [ ] Script: submit CPU job → running → key → paused → resumed → keys for grace → requeued + no containers → Win+L → runs → hold/release → result.txt back
  - Manual still: fast user switching, full-screen detection, real installs on family PCs
- [x] UI: Run time on a requeued job shows time since creation (job 10: 8m58s after ~1 min of running): `started` now resets on every requeue (2026-12-09)
- [x] UI: a locked session shows as "idle 24h00m"; now "away", with the reason (screen locked, …) on the card (2026-12-09)
- [x] Security: "Any container" image starting with `-` was passed to `podman run` as a flag (`--privileged`, `--volume=/:/host`); refused by hub and worker (2026-12-09)
- [x] Worker: heartbeats during input download and result upload, so multi-GB transfers no longer outlive the 90 s lease and get requeued (2026-12-09)
- [x] Worker: a 401 (worker removed or token rotated) stops the running job instead of finishing a duplicate (2026-12-09)
- [x] CI: GitHub Actions runs gofmt, vet (Linux + Windows), `go test -race`, builds (2026-12-09)
- [ ] Job events table (job, attempt, worker, event, time) + `PRAGMA user_version` migrations: unblocks the JSON API below, exact run time without paused time, attempt history on the job page, ntfy
- [?] `wslc` (WSL container) as a Windows runtime instead of Docker Desktop: Docker-style CLI (`wslc run -d --name -e -p`, `--gpus all`) built into WSL; seen in the energon-win11 VM (Insider build 26300). Check flag coverage vs runArgs (run/rm -f/ps/pull/labels), allow `runtime = wslc` in config.go, simplify install-worker.ps1; check which Windows builds ship it
- [ ] Family PCs (blaster, corgmaster): Docker Desktop + install-worker.ps1 once the VM test passes; pick busy_processes per machine
- [x] Remote: public GitHub repo siliconjesus/energon (2026-12-08, MIT); internal git hosting still TBD for later
- [ ] Image registry for job images so Windows workers need not build images locally (OpenShift internal registry or Quay)

## Ideas
- [?] Hub-side per-worker schedule (for example, never before 23:00 on school nights)
- [?] Checkpoint-aware jobs: keep `/out` of a preempted attempt and pass it to the next as `/in/resume`
- [?] Ollama as a long-lived service on idle workers (keep the model loaded between prompts) instead of one container per prompt
- [?] Notifications when a job finishes (ntfy), linked to the observability plan
- [ ] Strip ANSI escapes from logs on the hub side for all jobs (Ollama progress bars; small)
- [?] AMD GPU support (rocm-smi, /dev/kfd)
