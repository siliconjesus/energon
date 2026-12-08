# energon task list

Status keys: `[ ]` to do, `[~]` in progress, `[!]` blocked, `[?]` idea (not committed to), `[x]` done, `[-]` dropped.

## Done (2026-12-08)
- [x] Hub: queue, leases with heartbeats and expiry, requeue on preemption or lost worker, cancel, run again, delete
- [x] Hub UI (htmx): queue and workers dashboard, new job (LLM / image / any container, file uploads), job page with live log and results gallery, workers page (add, drain, new token, remove)
- [x] Worker (Linux): GNOME idle monitor + logind, busy processes, GPU load, hold file; pause → resume or requeue after grace; podman + CDI
- [x] Worker (Windows): GetLastInputInfo, full-screen detection, other user at the console; Docker Desktop; logon-task installer (untested)
- [x] Tested on perceptor: CPU job with inputs and nested outputs; pause, resume and grace requeue; LLM job on the RTX 5060 Ti (CUDA JIT cache in /cache: 34 s → 1.4 s); SDXL-turbo images (0.5 s each once loaded)
- [x] Single sign-on (OIDC, Keycloak): energon-users / energon-admins, job owners, admin-only worker controls, break-glass password; tested with test/oidc/run.sh (2026-12-08)

## Next
- [ ] Keycloak (RHBK) in the lab, federated to IdM (homelab-infra; before AAP); then point the hub at it
  - [ ] Family IdM accounts: homelab-infra idm-users.yml from inventory/idm-users.csv
  - [ ] Check whether Keycloak can change an expired IdM password at first login (else users set it in the IdM web UI first)
  - [ ] HTTPS for the hub (IdM certificate) so session cookies are Secure
- [~] Windows test VM on perceptor (`test/windows-vm/`): VM built (energon-win11); WSL 2 nested virt fix applied 2026-12-08
  - [ ] Open TCP 8090 from the libvirt zone to the host hub (runtime firewalld rule, needs sudo)
  - [x] Docker Desktop in the VM runs (2026-12-08, after dropping the Hyper-V enlightenments and using 1 socket x 4 cores)
  - [ ] Install with install-worker.ps1; test idle, full-screen, lock screen, fast user switching, hold/release with a CPU job
  - [ ] After testing: turn off OneDrive sync in the VM (it's signed in with the personal Microsoft account and synced personal files, tax forms included)
  - [ ] Debloat the VM further (remove preinstalled apps, Copilot, news/weather widgets, Outlook, etc.)
- [ ] Hub home: rootless Quadlet on laserbeak next to beacon (port 8090), later OpenShift (devastator); SSO via Keycloak, break-glass password set
- [ ] perceptor worker as a user service, from ansible-workstation (role or tasks: binary, config from vault, unit, linger)
- [?] `wslc` (WSL container) as a Windows runtime instead of Docker Desktop: Docker-style CLI (`wslc run -d --name -e -p`, `--gpus all`) built into WSL; seen in the energon-win11 VM (Insider build 26300). Check flag coverage vs runArgs (run/rm -f/ps/pull/labels), allow `runtime = wslc` in config.go, simplify install-worker.ps1; check which Windows builds ship it
- [ ] Family PCs (blaster, corgmaster): Docker Desktop + install-worker.ps1 once the VM test passes; pick busy_processes per machine
- [ ] Internal git hosting (system TBD) and a remote for this repo
- [ ] Image registry for job images so Windows workers need not build images locally (OpenShift internal registry or Quay)

## Ideas
- [?] Hub-side per-worker schedule (for example, never before 23:00 on school nights)
- [?] Checkpoint-aware jobs: keep `/out` of a preempted attempt and pass it to the next as `/in/resume`
- [?] Ollama as a long-lived service on idle workers (keep the model loaded between prompts) instead of one container per prompt
- [?] Notifications when a job finishes (ntfy), linked to the observability plan
- [?] Strip ANSI escapes from logs on the hub side for all jobs
- [?] AMD GPU support (rocm-smi, /dev/kfd)
