#!/usr/bin/env bash
# usage: vm-suite.sh FORGEHAND_CHECKOUT
#
# Starts a real libvirt in a privileged Fedora CI container that has /dev/kvm.
# On nested VMs it then runs TestProvisioning, TestFilterAndTPM, and forgehand's
# internal/vmtest with this plugin. It installs packages and changes system state, so it is
# only for a throwaway machine. Both projects run it in CI. With VM_SUITE_SHORT
# set it leaves out the tests that wait minutes for a lease to run out.
set -euo pipefail

# To move to another release, check the new sum against Fedora's signed
# CHECKSUM file in the same directory.
image=Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2
image_sha256=50bdc5e70f6a24f540932d15411c1c6ae9fcfa40fb990d876d83c5cc823b2ad0
image_url=https://download.fedoraproject.org/pub/fedora/linux/releases/45/Cloud/x86_64/images/$image

nvram=OVMF_VARS_4M.qcow2
pool=/var/lib/libvirt/images
logs=/var/log/libvirt

die() {
  echo "vm-suite: $*" >&2
  exit 1
}

show_logs() {
  # The job's log is public, and libvirt writes the host name to its own.
  # The image has no guest agent, and libvirt logs each question to it.
  grep -v -e 'hostname:' -e 'Guest agent is not' "$logs/daemons.log" 2>/dev/null | tail -n 20 || true
}
trap '[[ $? -eq 0 ]] || show_logs' EXIT

[[ $# -eq 1 ]] || die "usage: vm-suite.sh FORGEHAND_CHECKOUT"
forgehand=$(realpath "$1")
cd "$(dirname "$0")/.."
git log -1 --format='fleeting-plugin-libvirt %h %s'
git -C "$forgehand" log -1 --format='forgehand %h %s'

[[ -c /dev/kvm ]] || die "/dev/kvm is missing; the suite does not fall back to emulation"

# The filter driver needs ebtables. Without iptables-nft, dnf picks the legacy one,
# whose kernel module the container cannot load.
dnf install -y -q --setopt=install_weak_deps=False --setopt=minrate=1M --setopt=timeout=15 \
  libvirt-client libvirt-daemon-config-nwfilter libvirt-daemon-driver-network libvirt-daemon-driver-nwfilter libvirt-daemon-driver-qemu libvirt-daemon-driver-storage-core \
  libvirt-daemon-log libvirt-daemon-proxy qemu-kvm-core edk2-ovmf dnsmasq iptables-nft swtpm swtpm-tools >/dev/null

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

cp "/usr/share/edk2/ovmf/$nvram" "$pool/"

# libvirt makes a cgroup for each VM, which the kernel refuses below a cgroup
# that holds processes, as the container's root does.
mkdir /sys/fs/cgroup/job
while read -r pid; do
  echo "$pid" >/sys/fs/cgroup/job/cgroup.procs || true # it may have exited
done </sys/fs/cgroup/cgroup.procs

# One daemon for each driver, as Fedora ships it. The plugin reaches them
# through virtproxyd, which keeps a connection open when virtqemud restarts.
# The log setting is exported for the test that starts virtqemud again.
virtlogd --daemon
export LIBVIRT_LOG_OUTPUTS="3:file:$logs/daemons.log"
for daemon in virtnetworkd virtnwfilterd virtstoraged virtqemud virtproxyd; do
  "$daemon" --daemon
done
export LIBVIRT_DEFAULT_URI=qemu:///system

virsh pool-create-as images dir --target "$pool"
# Not libvirt's stock network: its subnet can hide the job's own DNS server.
# DHCP leaves out the last address, which TestFilterAndTPM takes unasked.
virsh net-create /dev/stdin <<'XML'
<network>
  <name>default</name>
  <ip address='192.0.2.1' netmask='255.255.255.0'>
    <dhcp><range start='192.0.2.2' end='192.0.2.253'/></dhcp>
  </ip>
</network>
XML

export FLEETING_LIBVIRT_BASE_VOLUME=$image
export FLEETING_LIBVIRT_NVRAM_TEMPLATE=$nvram
export FLEETING_LIBVIRT_DHCP_SERVER=192.0.2.1
export FLEETING_LIBVIRT_SPOOFED_ADDRESS=192.0.2.254
export FORGEHAND_LIBVIRT_PLUGIN=/tmp/fleeting-plugin-libvirt
go build -o "$FORGEHAND_LIBVIRT_PLUGIN" ./cmd/fleeting-plugin-libvirt

short=() slow=
if [[ -n ${VM_SUITE_SHORT:-} ]]; then
  short=(-short) slow='TestAdopt|TestReapLate|TestReapRunner|TestPluginCut|TestIdleGuard'
fi

vms=0
# run DIR TIMEOUT ARGS... runs go test in DIR. go test also passes when a test
# skips or no longer exists, so a skip fails here, as does a run without a VM.
# Only the slow tests may skip, and only in a short run.
# QEMU leaves one log for each VM it started.
run() {
  local before=$vms skipped
  (cd "$1" && go test -count=1 -v -timeout "$2" "${short[@]}" "${@:3}") | tee /tmp/test.log
  skipped=$(sed -nE 's/^ *--- SKIP: ([^ ]+).*/\1/p' /tmp/test.log | grep -vxE "$slow" || true)
  [[ -z $skipped ]] || die "skipped: $skipped"
  vms=$(find "$logs/qemu" -name '*.log' | wc -l)
  ((vms > before)) || die "no VM ran in $*"
}
run . 5m -run '^TestProvisioning$' ./cmd/fleeting-plugin-libvirt
run . 5m -run '^TestFilterAndTPM$' ./cmd/fleeting-plugin-libvirt
# The slow tests run at once. They wait far more than they compute.
run "$forgehand" 20m -parallel 8 ./internal/vmtest

domains=$(virsh list --all --name | sed '/^$/d')
[[ -z $domains ]] || die "domains left behind: $domains"
volumes=$(find "$pool" -mindepth 1 ! -name "$image" ! -name "$nvram")
[[ -z $volumes ]] || die "volumes left behind: $volumes"

echo "vm-suite: $vms VMs ran and nothing was left behind"
