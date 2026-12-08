#!/bin/sh
# Delete the Windows test VM, its NVRAM, TPM state and disk.
set -eu
name=${1:-energon-win11}
virsh -c qemu:///system destroy "$name" 2>/dev/null || true
virsh -c qemu:///system undefine "$name" --nvram --tpm --remove-all-storage
