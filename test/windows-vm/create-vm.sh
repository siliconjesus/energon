#!/bin/sh
# Create a Windows 11 test VM for the energon Windows worker on this host's
# libvirt (qemu:///system; your user must be in the libvirt group).
#
#   ./create-vm.sh ~/Downloads/<windows-11>.iso [name]
#
# The VM has no GPU (the host's only NVIDIA card stays with the host), so it
# tests the Windows idle detection, Docker Desktop and the worker plumbing with
# CPU jobs. Devices are SATA + e1000e so Windows needs no extra drivers, and the
# CPU is host-passthrough so WSL2 (Docker Desktop) can use nested virtualization.
# The Hyper-V enlightenments virt-install adds for Windows are removed: with them,
# Windows on an AMD host thinks it runs under Hyper-V, finds no nested support
# there, and WSL2 fails with "Nested virtualization is not supported".
# One socket with 4 cores: client Windows uses only 1-2 sockets, so 4 sockets x 1
# core left it on a single CPU.
set -eu
iso=${1:?usage: $0 windows.iso [name]}
name=${2:-energon-win11}
[ -r "$iso" ] || { echo "cannot read $iso" >&2; exit 1; }
case $iso in /*) ;; *) iso=$PWD/$iso ;; esac

virt-install --connect qemu:///system \
  --name "$name" --osinfo win11 \
  --memory 8192 --vcpus 4,sockets=1,cores=4,threads=1 --cpu host-passthrough \
  --boot uefi,firmware.feature0.name=secure-boot,firmware.feature0.enabled=yes,firmware.feature1.name=enrolled-keys,firmware.feature1.enabled=yes \
  --tpm backend.type=emulator,backend.version=2.0,model=tpm-crb \
  --disk path=/var/lib/libvirt/images/"$name".qcow2,size=80,format=qcow2,bus=sata \
  --cdrom "$iso" \
  --network network=default,model=e1000e \
  --graphics spice --video qxl --sound none \
  --xml xpath.delete=./features/hyperv \
  --clock offset=localtime,rtc_tickpolicy=catchup,pit_tickpolicy=delay,hpet_present=no,hypervclock_present=no \
  --noautoconsole

echo "Created $name. Open the console with: virt-manager --connect qemu:///system --show-domain-console $name"
