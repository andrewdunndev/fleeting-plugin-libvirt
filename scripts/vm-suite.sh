#!/usr/bin/env bash
# Starts a real libvirt in a privileged Fedora CI container that has /dev/kvm,
# then runs TestProvisioning on nested VMs. It installs packages and changes
# system state, so it is only for a throwaway machine.
set -euo pipefail

# To move to another release, check the new sum against Fedora's signed
# CHECKSUM file in the same directory.
image=Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2
image_sha256=50bdc5e70f6a24f540932d15411c1c6ae9fcfa40fb990d876d83c5cc823b2ad0
image_url=https://download.fedoraproject.org/pub/fedora/linux/releases/45/Cloud/x86_64/images/$image

pool=/var/lib/libvirt/images
logs=/var/log/libvirt

die() {
  echo "vm-suite: $*" >&2
  exit 1
}

show_logs() {
  # The log is public, and libvirtd writes the host name to it.
  tail -n 40 "$logs/libvirtd.log" 2>/dev/null | grep -v 'hostname:' || true
}
trap '[[ $? -eq 0 ]] || show_logs' EXIT

[[ -c /dev/kvm ]] || die "/dev/kvm is missing; the suite does not fall back to emulation"

dnf install -y -q --setopt=install_weak_deps=False --setopt=minrate=1M --setopt=timeout=15 \
  libvirt-client libvirt-daemon libvirt-daemon-driver-network libvirt-daemon-driver-qemu \
  libvirt-daemon-driver-storage-core qemu-kvm-core dnsmasq >/dev/null

image_ok() { echo "$image_sha256  $pool/$image" | sha256sum --check --status; }

# Other jobs can write to /cache, so the check is on the copy that gets used.
if cp "/cache/$image" "$pool/" 2>/dev/null && image_ok; then
  echo "guest image: cached"
else
  echo "guest image: downloading"
  curl -fsSL --retry 3 --retry-all-errors --speed-limit 1000000 --speed-time 15 -o "$pool/$image" "$image_url"
  image_ok || die "$image does not have the pinned SHA-256"
  if [[ -w /cache ]]; then
    cp "$pool/$image" /cache/ || rm -f "/cache/$image"
  fi
fi

# libvirt makes a cgroup for each VM, which the kernel refuses below a cgroup
# that holds processes, as the container's root does.
mkdir /sys/fs/cgroup/job
while read -r pid; do
  echo "$pid" >/sys/fs/cgroup/job/cgroup.procs || true # it may have exited
done </sys/fs/cgroup/cgroup.procs

virtlogd --daemon
LIBVIRT_LOG_OUTPUTS="3:file:$logs/libvirtd.log" libvirtd --daemon
export LIBVIRT_DEFAULT_URI=qemu:///system

virsh pool-create-as images dir --target "$pool"
# Not libvirt's stock network: its subnet can hide the job's own DNS server.
virsh net-create /dev/stdin <<'XML'
<network>
  <name>default</name>
  <ip address='192.0.2.1' netmask='255.255.255.0'>
    <dhcp><range start='192.0.2.2' end='192.0.2.254'/></dhcp>
  </ip>
</network>
XML

FLEETING_LIBVIRT_BASE_VOLUME=$image \
  go test -count=1 -timeout 5m -run '^TestProvisioning$' -v ./cmd/fleeting-plugin-libvirt

# go test also passes when the test skips or no longer exists. QEMU leaves one
# log for each VM it started.
vms=$(find "$logs/qemu" -name 'itest-*.log' | wc -l)
((vms > 0)) || die "no VM ran"

domains=$(virsh list --all --name | sed '/^$/d')
[[ -z $domains ]] || die "domains left behind: $domains"
volumes=$(find "$pool" -mindepth 1 ! -name "$image")
[[ -z $volumes ]] || die "volumes left behind: $volumes"

echo "vm-suite: $vms VMs ran and nothing was left behind"
