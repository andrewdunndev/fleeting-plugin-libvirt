# Configuration

These keys go in `[runners.autoscaler.plugin_config]` for GitLab Runner, or `[scalesets.autoscaler.plugin_config]` for forgehand. The [README](../README.md#set-it-up) has a complete example. The plugin refuses to start with a key it does not know, and names it.

"Partition" below means a control group (cgroup) path, which is how Linux limits a set of processes together.

| Key | Default | Meaning |
|---|---|---|
| `pool_name` | required | storage pool that holds the base volume and gets the disks of the VMs |
| `base_volume_name` | required | volume (disk image) in the pool that every VM starts from |
| `name_prefix` | required | start of every VM and volume name. Letters, digits, `.`, `_` and `-`; starts with a letter or digit and ends in `-`. Must be different for every runner entry and scale set on the server, because the plugin deletes what carries its prefix |
| `firmware` | required | `bios` or `efi`, whichever the base volume boots with; see [UEFI and secure boot](#uefi-and-secure-boot) |
| `vcpu_count` | `2` | virtual CPUs of each VM |
| `memory_mib` | `4096` | memory of each VM |
| `disk_size_gib` | base size | disk size of each VM, never below the base volume |
| `network_name` | `default` | libvirt network of the VM's one interface |
| `nwfilter` | none | libvirt network filter for that interface; it must exist. See [Guest network](#guest-network) |
| `nwfilter_parameters` | none | map of strings passed to the filter; needs `nwfilter` |
| `max_size` | no limit | most VMs that the plugin reports it can make. The runner's `max_instances` applies as well |
| `title` | none | title of each VM in libvirt, one line |
| `uri` | `qemu:///system` | address of the local libvirt; a session URI needs `?socket=`. See [Another libvirt socket](#another-libvirt-socket) |
| `resource_partition` | none | partition that the VMs run in, such as `/machine/ci`; it must exist |
| `lock_file` | none | file that lets several plugin processes create VMs one at a time; see [Limits for several runners](#limits-for-several-runners) |
| `memory_budget_mib` | none | map of partition to MiB, the most memory for the VMs in it; `"/"` caps every VM on the server, and an empty name is refused; needs `lock_file` |
| `memory_overhead_mib` | `1024` | what each VM counts against a budget on top of its memory, for QEMU itself and the disk cache. `0` means the default |
| `reserved_host_memory_mib` | `0` (off) | memory to keep free on the server; needs `lock_file` |
| `admit_command` | none | your own check before each VM; needs `lock_file`. See [Your own check](#your-own-check) |
| `reap_after` | none | duration such as `"2h30m"`, at least `5m`, after which a VM without a runner may be deleted; see [Leftover VMs](operations.md#leftover-vms) |
| `secure_boot` | `false` | turns secure boot on; needs `firmware = "efi"` |
| `nvram_template` | none | qcow2 volume in the pool with the UEFI settings that each VM starts from. Required with `efi`, refused with `bios` |
| `tpm` | `false` | gives each VM an emulated TPM 2.0; see [TPM](#tpm) |
| `pci_devices` | none | PCI addresses such as `"0000:03:00.0"`; each VM gets one of these devices. See [PCI devices](#pci-devices) |

The VM's CPU is the server's own (`host-passthrough`). A job can therefore start VMs itself when nested virtualization is on in the server's `kvm_intel` or `kvm_amd` module. No key is needed.

## Guest network

GitLab Runner and forgehand do not verify the SSH host key of a VM. A VM that takes over the address of another VM would receive that VM's SSH session, and with it the job. Port isolation on the network does not prevent this, because a VM can still send the server a false ARP answer (the message that says which machine has an address). A network filter does. libvirt ships one, `clean-traffic`:

```toml
[runners.autoscaler.plugin_config]
  network_name = "default"
  nwfilter = "clean-traffic"

  [runners.autoscaler.plugin_config.nwfilter_parameters]
    CTRL_IP_LEARNING = "dhcp"
    DHCPSERVER = "192.168.122.1"
```

Replace `192.168.122.1` with the address of your network's DHCP server. For a network that libvirt manages, that is the `ip address` in `sudo virsh net-dumpxml default`.

- Keep `CTRL_IP_LEARNING = "dhcp"`: a VM may then use only an address that DHCP gave it. libvirt's default, `any`, accepts the first address the VM sends from, so a VM can claim another's address before that one's first packet.
- A VM that runs a DHCP server can still answer another VM. The filter then drops the traffic of the VM that took the false address. Its job fails, but its session goes to no one else.
- libvirt does not filter a network card given to a VM with `pci_devices`. On an SR-IOV card, `spoofchk on` stops false MAC addresses only, not false ARP or IP. Use the VM's normal interface with `nwfilter` instead.

## Limits for several runners

Each runner entry has its own `max_instances`, but nothing adds them up. If several entries, or GitLab Runner and forgehand, share a server, give them a common `lock_file` and a memory limit:

```toml
[runners.autoscaler.plugin_config]
  memory_mib = 4096
  resource_partition = "/machine/ci/forks"
  lock_file = "/run/ci/admission.lock"
  reserved_host_memory_mib = 4096

  [runners.autoscaler.plugin_config.memory_budget_mib]
    "/machine/ci" = 32768
    "/machine/ci/forks" = 16384
```

Before the first start, make two things that neither the plugin nor libvirt creates:

- **The directory of `lock_file`.** `/run` is empty after each boot, so let systemd make `/run/ci` and the file in it. Every account that runs the plugin must be able to read the file. Do not use a directory that everyone can write to, such as `/tmp`.

  ```sh
  printf '%s\n' 'd /run/ci 0755 root root -' 'f /run/ci/admission.lock 0644 root root -' |
    sudo tee /etc/tmpfiles.d/ci.conf
  sudo systemd-tmpfiles --create /etc/tmpfiles.d/ci.conf
  ```

- **The partition.** `/machine/ci/forks` is the systemd slice `machine-ci-forks.slice`:

  ```sh
  sudo systemctl start machine-ci-forks.slice
  ```

  A slice started by hand is gone after a reboot, so give it a unit file and enable it. You can set `MemoryMax` in that file, above the budget, as a last guard: the kernel then kills processes in the slice when it is reached.

How the limits work:

- **`memory_budget_mib`** limits the VMs in a partition and all partitions below it, whoever started them. Each counts with its configured memory plus `memory_overhead_mib`. A VM that would pass the budget is refused. An entry may name only its own `resource_partition` and those above it. A VM without a partition is in `/machine`.
- An entry that runs in `/machine/ci` and names only `/machine/ci` is not held to the budget of `/machine/ci/forks`, and its VMs do not count there.
- **`reserved_host_memory_mib`** compares the memory available on the server with what the new VM and the reserve need. Memory that running VMs may still claim is subtracted first, for every VM on the server.
- Use the same `lock_file`, `memory_overhead_mib` and budget for a partition in every entry. An entry without a budget is counted by the others, but nothing limits it.
- There is no queue. Freed memory goes to the entry that asks first, so a large VM can wait behind small ones. Nothing is stored, so VMs that outlive a restart still count.
- The plugin does not start if one VM alone is over a budget. If it cannot read the memory in use, the create fails with `memory check for NAME`.

An entry waits up to five minutes for `lock_file`, then the create is refused.

### Your own check

`admit_command` runs with `/bin/sh -c` after the memory checks, while the plugin holds `lock_file`. Use it for limits other than memory, such as disk space. If it exits with anything but 0, the VM is refused. After two minutes it is killed with its children, which refuses the VM too. It gets `FLEETING_LIBVIRT_NAME`, `FLEETING_LIBVIRT_MEMORY_MIB` and `FLEETING_LIBVIRT_VCPU_COUNT` in its environment.

### Holds after a refusal

The plugin does not try again at once when a VM was refused, the wait for `lock_file` timed out or no PCI device was free. It holds new creates for 15 seconds, so a VM starts soon after there is room. When something is stuck, because the wait for `lock_file` timed out or `admit_command` was killed, each further hold is twice as long, up to five minutes. A successful create ends the series.

During a hold, creates fail with `creates held for TIME after a refusal: CAUSE`. TIME is what remains, and CAUSE is the refusal to fix. VMs that were already started in the same request stay.

## UEFI and secure boot

`firmware = "efi"` needs libvirt 9.2.0 or newer, OVMF (UEFI firmware for VMs) with its qcow2 firmware files, and a base volume that boots with UEFI. The VM is a `q35` machine.

It also needs `nvram_template`, a file with the UEFI settings. Each VM gets a copy, which is deleted with it. The file must be qcow2, so convert a raw one. Replace `OVMF_VARS.fd` with your raw file, and `ci` with your pool and its directory:

```sh
qemu-img convert -f raw -O qcow2 OVMF_VARS.fd vars.qcow2
sudo install -m 0644 vars.qcow2 /var/lib/libvirt/images/ci/
sudo virsh pool-refresh ci
```

For `secure_boot`, the template must already hold the keys that the guest should trust: a platform key (PK) and signature database (db) of your own, added with `virt-fw-vars`.

Do not use `secure_boot` on a server that is itself a VM. It turns on SMM, a CPU mode that the firmware requires, and under nested virtualization the guest kernel can hang while it starts. The VM then never answers over SSH.

## TPM

`tpm = true` needs libvirt 8.6.0 or newer, and `swtpm` and `swtpm-tools` on the server. Each VM gets a new, empty TPM (model `tpm-tis`), so nothing passes from one job to the next. A base image whose disk is encrypted to a TPM does not unlock, because its key is bound to the TPM it was made with.

libvirt deletes the TPM's state when it stops the VM, but leaves a log for each VM, and the state of a VM that ended in another way. Delete both by age.

## PCI devices

`pci_devices` gives each VM one device from the list, such as a GPU, for as long as the VM exists.

**Use it only for repositories you trust.** A device can carry data or changed firmware from one job to the next. Only the device's own reset clears it, and some devices have no reliable reset.

What the server needs, which the plugin checks when it starts:

- The IOMMU is on. It is the hardware that confines a device to its VM, and it does so per IOMMU group, a set of devices that cannot be separated.
- Each device in the list is bound to the driver `vfio-pci` at boot. So is every other device in its group, except PCI bridges.
- No two devices in the list share a group. A virtual function of an SR-IOV card is an ordinary address here.
- `uri` is not a session URI.
- libvirt has its node-device driver. Fedora's package `libvirt` brings it. A server with only some of libvirt's packages needs `libvirt-daemon-driver-nodedev` too. Without it, the plugin says `reading node device` and tells you to check the address, although the address is right. `sudo virsh nodedev-list --cap pci` must list the device.

If one of these is missing, the plugin does not start, and no VM of that runner does either. A device that is back on its normal driver after a reboot is enough for that.

The `vfio-pci.ids` option binds by device ID, so it also takes any other device with the same ID. It has no effect when the normal driver takes the device first, for example in the initrd. A udev rule binds one device by its address. Put this in `/etc/udev/rules.d/70-vfio-pci.rules`, on one line, with your address:

```
ACTION=="add", SUBSYSTEM=="pci", KERNEL=="0000:03:00.0", DRIVER!="vfio-pci", ATTR{driver_override}="vfio-pci", RUN+="/usr/sbin/modprobe vfio-pci", RUN+="/bin/sh -c 'echo $kernel > /sys/bus/pci/devices/$kernel/driver/unbind; echo $kernel > /sys/bus/pci/drivers_probe'"
```

At boot, udev runs it for the device if `vfio-pci` does not have it yet. `driver_override` lets only `vfio-pci` bind the device. The commands load that driver, take the device from its current driver and have the kernel look for a driver again. Add one such line for each device in the list and for each other device in its group, except PCI bridges. **Do not name a device that the server itself needs**, such as its disk controller or its only network card.

Set the runner's `max_instances` to at most the number of devices. The runner refuses a higher number, because the plugin reports the size of the list, or `max_size` when that is smaller.

A device is free when no running VM on the server, from this plugin or not, uses it or another device in its group. The plugin reads this from libvirt each time, so a restart changes nothing. If all are in use, the create fails with `no free device in plugin_config.pci_devices`.

Before each create, the plugin checks the driver of the device and its group again. It skips a device that is no longer on `vfio-pci`, and uses it again once it is back, without a restart. If no device in the list is usable, the create fails with the reason for each.

## Another libvirt socket

The plugin always uses a local unix socket and refuses any other kind of address. For `qemu:///system` that is `/var/run/libvirt/libvirt-sock`. For a socket elsewhere, replace PATH with its path:

```toml
uri = "qemu+unix:///system?socket=PATH"
```

A session libvirt, your own user's, needs `qemu+unix:///session?socket=PATH`, with its socket's path. `qemu:///session` without `?socket=` is refused, because it would use the system socket.
