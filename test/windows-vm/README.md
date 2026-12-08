# Windows test VM

A Windows 11 VM on the Linux host, for testing the Windows worker: idle
detection, full-screen detection, lock screen, fast user switching, Docker
Desktop, and the installer. It has **no GPU** (the host's NVIDIA card stays with
the host), so test with *Any container* jobs with "needs a GPU" unchecked.

## 1. Get an ISO

Windows 11 Enterprise **evaluation** (90 days, no key) from the Microsoft
Evaluation Center is easiest: setup offers "Domain join instead", which gives a
local account without a Microsoft account. Save it to `~/Downloads`.

## 2. Create the VM

```sh
test/windows-vm/create-vm.sh ~/Downloads/<the-iso>.iso
virt-manager --connect qemu:///system --show-domain-console energon-win11
```

8 GB RAM, 4 vCPUs, 80 GB disk, UEFI with Secure Boot, TPM 2.0, SATA disk and
e1000e NIC (no extra drivers), host-passthrough CPU (WSL 2 needs nested
virtualization; `kvm_amd nested=1` is already on). It uses libvirt's `default`
NAT network, so the host is `192.168.122.1` from inside the VM.

## 3. Let the VM reach the hub on the host

libvirt's firewalld zone rejects everything but DHCP/DNS/SSH from VMs. For the
test, open the hub port in that zone until the next reboot (no `--permanent`):

```sh
sudo firewall-cmd --zone=libvirt --add-port=8090/tcp
```

Run the hub on all interfaces (`energon-hub -listen :8090 -downloads bin/ ...`),
copy `deploy/windows/install-worker.ps1` into `bin/`, and add a worker named
`energon-win11` on the Workers page.

## 4. In the VM

1. Install Docker Desktop (WSL 2 backend; let it install WSL), start it, and set
   it to start at sign-in.
2. In PowerShell (not as admin):
   ```powershell
   iwr http://192.168.122.1:8090/downloads/install-worker.ps1 -OutFile install-worker.ps1
   powershell -ExecutionPolicy Bypass -File .\install-worker.ps1 -HubUrl http://192.168.122.1:8090 -Token TOKEN -Name energon-win11
   ```

## 5. Test checklist

First pass 2026-12-08 (job 10, alpine CPU job): the checked items passed.

- [x] `energon-worker.exe status` changes with mouse input (idle seconds reset)
- [x] Idle 5 min → worker shows **idle** on the hub; a CPU job runs and returns results
- [x] Move the mouse during a job → **paused** within ~15 s; leave it → resumes after 1 min
- [x] Keep using it for 2 min → job **requeued**, container gone (`docker ps -a`)
- [x] Lock the screen (Win+L) → counts as away
- [ ] A full-screen app (video player full screen, or a DirectX demo) → **busy** without input
- [ ] Second local account + fast user switching → **busy** ("another user … at the console")
- [ ] `hold` / `release`; reboot → task restarts the worker at sign-in; leftover containers removed

## Remove

```sh
test/windows-vm/destroy-vm.sh
```
