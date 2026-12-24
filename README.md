![hero](hero.svg)

# fleeting-plugin-libvirt

[![pipeline](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/badges/main/pipeline.svg)](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/pipelines)
[![license](https://img.shields.io/badge/license-MIT-green)](LICENSE)
![built with GitLab](https://img.shields.io/badge/built_with-GitLab-FC6D26?logo=gitlab)

A [fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugin that runs each instance as a libvirt VM cloned from one base volume.

Each instance is a qcow2 overlay on `base_volume_name` plus a transient domain
that libvirt removes when it stops. The plugin talks to libvirt in pure Go, so the binary is static and needs no libvirt headers. The documented and tested transport is the local unix socket; only the local unix socket is supported. It deletes
only what it created under its `name_prefix`, and deletes nothing at Init or Shutdown,
so a restart or a second process with its own `name_prefix` on
the same libvirt never destroys a running instance. The optional `reap`
subcommand removes VMs under any prefix, but only those whose lease ran out and
whose daemon is gone. No hardware is needed to build or test it.

## Install

Pull a release from this project's container registry with
[fleeting-artifact](https://gitlab.com/gitlab-org/fleeting/fleeting-artifact),
or build `./cmd/fleeting-plugin-libvirt` and put the binary on `PATH`.

```
fleeting-artifact install registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.3
```

Set `FLEETING_PLUGIN_PATH` to the same directory when you install and when you run, or set `plugin` to a binary path.

### Requirements

- A KVM host, and read and write access to the libvirt socket for the account running the plugin.
- For `firmware = "efi"`, libvirt 9.2.0 or newer on the host, checked at Init, and OVMF qcow2 firmware descriptors installed.
- For `firmware = "efi"`, an NVRAM template volume in the pool: a qcow2 copy of the firmware variable store, with the keys the guest should trust enrolled (a custom PK and db made with virt-fw-vars for `secure_boot`). Convert a raw store before uploading it to the pool: `qemu-img convert -f raw -O qcow2 <in> <out>`.
- For `tpm`, swtpm and swtpm-tools on the host.
- For nested KVM in guests, the host's `nested` parameter on `kvm_intel` or `kvm_amd`. There is no key: the CPU is `host-passthrough`, so the guest sees `vmx` or `svm` exactly when the host does.
- For `pci_devices`, the IOMMU enabled, each address and every device in its IOMMU group (PCI bridges excepted) bound to `vfio-pci` at boot, and the system daemon, `qemu:///system`, with the plugin's account in the libvirt socket group. libvirt does the privileged work, so the plugin needs no root.
- A base image as described under Guest in How it behaves.

### Verify a release

```
cosign verify \
  --key https://gitlab.com/dunn.dev/pipeline/-/raw/main/containers/estate.pub \
  --insecure-ignore-tlog=true \
  registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.3.0
```

The key signs releases from 0.2.1 on, without a transparency log entry. For 0.2.0 and earlier, use the command in that tag's README.

## Use with GitLab Runner

```toml
[runners.autoscaler]
  plugin = "registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.3"
  capacity_per_instance = 1
  max_use_count = 1

  [runners.autoscaler.plugin_config]
    pool_name = "images"
    base_volume_name = "golden.qcow2"
    name_prefix = "ci-"
    firmware = "bios"

  [runners.autoscaler.connector_config]
    username = "root"
```

The isolation statements in this document assume one job per instance, which `capacity_per_instance = 1` and `max_use_count = 1` enforce; gitlab-runner reuses an instance indefinitely when `max_use_count` is unset.

The docker-autoscaler executor needs a docker CLI in the guest image. On a podman guest, install `podman-docker` so `docker system dial-stdio` works.

## Use with forgehand

```toml
[[scalesets]]
name = "example"
url = "https://github.com/owner/repo"
labels = ["self-hosted", "example"]

[scalesets.github_app]
client_id = "Iv1.0000000000000000"
installation_id = 12345678
private_key_path = "/run/credentials/forgehand.service/app.pem"

[scalesets.runner]
dir = "/opt/actions-runner"

[scalesets.autoscaler]
plugin = "registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.3"
max_instances = 4

[scalesets.autoscaler.plugin_config]
pool_name = "images"
base_volume_name = "golden.qcow2"
name_prefix = "forgehand-"
firmware = "bios"

[scalesets.autoscaler.connector_config]
protocol = "ssh"
username = "runner"
```

`name_prefix` must differ from every other plugin instance on the same libvirt, meaning each `[[runners]]` entry and each forgehand scale set.

## Configuration

An unknown key fails Init and names the key.

| Key | Default | Meaning |
|---|---|---|
| `uri` | `qemu:///system` | local libvirt URI: `qemu:///system`, `qemu:///session` or `qemu+unix:///system?socket=PATH`; remote transports are refused |
| `pool_name` | required | storage pool of the base volume and the overlays |
| `base_volume_name` | required | volume that instances clone |
| `name_prefix` | required | must end in `-`; every domain and volume is named `<prefix><tag>-<id>` |
| `max_size` | unbounded | upper bound on instances; the scaler's own cap applies either way. With `pci_devices` the reported size is the pool size, lowered by `max_size` when that is smaller |
| `firmware` | required | `bios` for the legacy BIOS domain, or `efi` for libvirt firmware autoselection on machine `q35` with a qcow2 loader and secure boot off |
| `secure_boot` | `false` | requires `firmware = "efi"`; selects secure-boot firmware with `enrolled-keys` off and turns SMM on |
| `nvram_template` | none | required with `firmware = "efi"`, rejected otherwise; a qcow2 volume in `pool_name`; any other format fails Init. Each instance gets a clone named `<domain>.nvram`, made before the domain is defined and deleted with it |
| `tpm` | `false` | adds a TPM 2.0 (model `tpm-tis`, swtpm emulator) to each instance; Init fails unless libvirt 8.6.0 or newer reports it, which needs swtpm and swtpm-tools on the host |
| `pci_devices` | none | a pool of PCI addresses such as `0000:03:00.0`, lower-cased and unique; each instance takes one by passthrough (`managed='no'`). Init fails unless each is bound to `vfio-pci`, no two share an IOMMU group, every group peer outside the pool is `vfio-pci` bound (PCI bridges, class `0x06xxxx`, excepted), and libvirt offers PCI hostdev with the vfio backend. Refused with a `session` URI. `max_instances` may not exceed the pool size; fleeting refuses it at start. Each instance holds one address until it is destroyed; see Hardware |
| `vcpu_count` | 2 | vCPUs per instance |
| `memory_mib` | 4096 | memory per instance |
| `disk_size_gib` | base size | overlay size, never below the base volume |
| `network_name` | `default` | libvirt network for the one interface |
| `nwfilter` | none | name of an existing libvirt nwfilter; each instance's interface gets `<filterref filter='NAME'>`. Init fails naming the filter when libvirt has none by that name. See Guest network |
| `nwfilter_parameters` | none | string map passed to the filter as `<parameter name= value=/>`; requires `nwfilter` |
| `title` | none | domain `<title>`, one line |
| `resource_partition` | none | cgroup partition such as `/machine/ci`; it must exist |
| `lock_file` | none | held across the memory checks, admission, volume creation and start of each instance; waiting longer than five minutes for it refuses that Increase. Use a directory that is not sticky and world-writable (for example under `/run`), shared by every account that runs the plugin |
| `admit_command` | none | run with `/bin/sh -c` under the lock; non-zero refuses that instance. After two minutes it is killed with its children, which refuses the instance too. Requires `lock_file` |
| `memory_budget_mib` | none | map of cgroup partition to MiB: the most memory the VMs in that partition and below it may be configured with, overhead included. Names only `resource_partition` and partitions above it. Requires `lock_file`; see Memory limits |
| `memory_overhead_mib` | 1024 | what each VM is charged against a budget on top of its memory, for QEMU itself and the page cache of its disk; 0 means the default. In a lab, VMs of 768 MiB took 867 MiB more each, all but 26 MiB of it page cache the host can reclaim |
| `reserved_host_memory_mib` | 0 (off) | host memory to keep available after the new instance and every running VM have touched all of theirs. Requires `lock_file`; see Memory limits |
| `reap_after` | none | duration such as `"2h30m"`, at least `5m`: leases each VM to the daemon that started the plugin, so that `reap` can remove it once that daemon is gone and the lease has run out. Unset, a VM has no lease and is never reaped. Needs `/proc`; see Leftover VMs |

`admit_command` sees `FLEETING_LIBVIRT_NAME`, `FLEETING_LIBVIRT_MEMORY_MIB` and
`FLEETING_LIBVIRT_VCPU_COUNT`. A refusal stops Increase; the instances already
started are returned without an error, and fleeting asks again later.

After a refusal, a lock timeout or a pool with no free device, Increase holds
further creates without running `admit_command`. The hold lasts 15 seconds and
doubles with each consecutive refusal, up to five minutes. A successful create
resets it. A refusal for memory always holds for 15 seconds, so freed memory is
soon used again. While held, Increase fails at once with
`creates held for <d> after a refusal: <cause>`, where `<d>` is what remains
of the hold and `<cause>` is the refusal that started it: a memory or
`admit_command` refusal (`admission refused for <name>: ...`), a lock wait that timed out, or
a pool with no free device.

### Memory limits

`memory_budget_mib` lets several runner entries and scale sets, in any number of
plugin processes, share one limit. A budget belongs to a partition. Under
`lock_file`, the plugin adds up the configured memory plus `memory_overhead_mib`
of every active VM in the partition or below it, whoever started it, and refuses
an instance that would pass the budget. A VM with no partition is in `/machine`.
To cap a group within the total, give it a partition of its own:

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

An entry in `/machine/ci` names only that budget, and its VMs do not count toward
the one for `/machine/ci/forks`.

- Give every entry on the host the same `lock_file` and `memory_overhead_mib`,
  and the same figure for each partition that entries share. The VMs of an entry
  without a budget are counted by the others, but nothing holds that entry back.
- libvirt does not create partitions. Start the slice first, here
  `machine-ci-forks.slice`. A `MemoryMax` on it, set above the budget, is a
  backstop: the kernel kills inside the slice when it is reached.
- `reserved_host_memory_mib` compares the host's `MemAvailable` with what the new
  instance and the reserve need, after setting aside the memory that active VMs
  anywhere on the host are configured with but have not touched. A VM whose
  resident size libvirt does not report counts as untouched.
- `admit_command` runs after both checks, under the same lock. Use it for what is
  not memory, such as disk space.
- Nothing is stored, so VMs that outlive a restart still count. There is no
  queue: freed memory goes to whichever entry asks first, and a large instance
  can wait behind small ones.
- Init fails when one instance alone is over a budget. When libvirt or
  `/proc/meminfo` cannot be read, the create fails with `memory check for <name>`,
  not with a refusal.

### Leftover VMs

A VM outlives the daemon that asked for it, so a daemon that dies and stays down
leaves its VMs running. With `reap_after` set, each VM carries a lease in its
libvirt metadata: the daemon's pid, start time and PID namespace, and an expiry.
Update renews it once it is a minute old, which fleeting's default interval makes
every minute or two, and Heartbeat renews it every time and fails if it cannot. A daemon that starts again claims
the VMs whose lease is still valid before it reports them, and removes those
whose lease ran out.

`fleeting-plugin-libvirt reap [-uri URI]` removes the rest. It reads every active
VM on the connection, needs no configuration, and removes a VM and its volumes
only when its lease ran out more than a minute ago **and** its daemon no longer
exists. It prints a line per VM removed and per VM of the plugin that has no
lease, and exits 1 when it could not judge or remove one. Run it from the shipped
[service](examples/fleeting-plugin-libvirt-reap.service) and
[timer](examples/fleeting-plugin-libvirt-reap.timer): one timer serves every
runner entry and scale set on the host. Install both as user units of a lingering
account in the `libvirt` group, since an SELinux host refuses a system service on
the libvirt socket. Use another account than forgehand's, or one dead user manager
stops both. That account installs its own copy of the plugin, because only the
account that ran fleeting-artifact can read what it installed. For a new version,
install it the same way and change the version in the service.

```
sudo useradd --system --create-home --home-dir /var/srv/vm-reap --groups libvirt vm-reap
sudo loginctl enable-linger vm-reap
sudo -H -u vm-reap fleeting-artifact install registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.3.0
sudo -u vm-reap mkdir -p ~vm-reap/.config/systemd/user
sudo install -o vm-reap -m 0644 fleeting-plugin-libvirt-reap.service fleeting-plugin-libvirt-reap.timer ~vm-reap/.config/systemd/user/
sudo -u vm-reap XDG_RUNTIME_DIR=/run/user/$(id -u vm-reap) systemctl --user enable --now fleeting-plugin-libvirt-reap.timer
```

While the timer runs, a leftover goes at most `reap_after` plus six minutes after
its daemon dies. Choose `reap_after` by what can still be running then:

- **gitlab-runner:** `"15m"`. It cannot resume a job, so its jobs end with it.
- **forgehand:** the longest job plus 30 minutes, so `"6h30m"` at GitHub's
  default limit of 360 minutes. A job goes on in the guest without the daemon,
  and nothing renews the lease meanwhile.

The 30 minutes assume that a job starts within 30 minutes of the VM being handed
out, or never. forgehand's start script sees to that from v0.3.0 on, daemon or no
daemon: it stops a runner that has started no job within `listen_timeout` plus
`idle_timeout` plus 5 minutes, 13 minutes by default. An older forgehand leaves
such a runner listening, and a job that starts late can be cut off by the reaper.
If you raise those timeouts, raise `reap_after` with them.

Before you go back to a plugin older than 0.3.0, disable the timer, and leave it
off while that version runs. An older plugin takes over VMs that carry a lease but
does not renew it, so the reaper would remove them while the daemon still uses them.

What it does not cover:

- A daemon that is alive keeps its VMs whatever their lease says, even if its
  plugin has died, because their jobs may be running.
- A daemon in a container has its own PID namespace, and `hidepid` on `/proc`
  hides other accounts' processes. The reaper cannot judge those VMs once their
  lease runs out: it leaves them, says so and exits 1. A daemon that starts later
  leaves them out too, with a warning, until you destroy the domain.
- A lease that cannot be read, such as one edited by hand, is treated the same.
- A volume whose VM is gone is deleted by the next plugin with that
  `name_prefix`, not by the reaper.

### Guest network

fleeting does not verify guest host keys, so a guest that answers a sibling's address receives that sibling's session. Port isolation on the network does not stop a guest's ARP reply reaching the host; only an nwfilter does. Attach `clean-traffic` and learn each address from DHCP, not from the first packet seen:

```toml
[runners.autoscaler.plugin_config]
  network_name = "ci"
  nwfilter = "clean-traffic"

  [runners.autoscaler.plugin_config.nwfilter_parameters]
    CTRL_IP_LEARNING = "dhcp"
    DHCPSERVER = "<address of the network's DHCP server>"
```

Without `CTRL_IP_LEARNING = "dhcp"` libvirt defaults to `any`, which locks an interface to the first address it sends from, so a guest can claim a sibling's address before the sibling's first packet. With `dhcp` only an address leased to the interface is allowed. `DHCPSERVER` names the network's DHCP server. It does not stop a DHCP server in one guest answering a sibling: a sibling that takes that lease has its traffic dropped by the filter, so its job fails, but the session is never diverted. An SR-IOV `pci_devices` NIC is not filtered by libvirt, and VF `spoofchk on` stops MAC spoofing only, not a forged ARP or IP claim; use a libvirt network interface with `nwfilter` for that.

### TPM

The TPM is validated against the system daemon. The vTPM does not replace the host TPM a disk was enrolled to: a TPM2 keyslot is bound to one TPM's state, which a fresh per-instance emulator cannot reproduce, so a `tpm2-luks` sealed image will not unlock in a second instance. Runner images use a direct block setup. libvirt deletes the TPM state when it stops the domain, but leaves a per-VM swtpm log on the host, and the state of a VM lost without libvirt's stop path persists; clean both by age on the host.

### Hardware

`pci_devices` is a pool; the plugin keeps no state beyond an in-process reservation. An address is free when neither it nor any member of its IOMMU group is passed through, as a hostdev, an interface or an NVMe disk, to any active domain on the connection, ours or not, read fresh from libvirt's domain XML. After a restart the domain list is the whole truth: a running device is never handed out twice and a free one is not lost. A create that fails counts as a taken device only when a fresh read now names the address or a group member; the next free address is then tried, and when none is left the volumes are removed and Increase stops, returning any instances already started. Any other create failure returns libvirt's error unchanged. Decrease needs nothing: the device returns to the pool when its domain ends and stays bound to `vfio-pci`. Use one address per IOMMU group, a single function at a time; a virtual function is an ordinary address.

A passed-through device can carry state from one job to the next. What survives a release is whatever the device's reset support provides, and a device with no reliable reset can keep firmware or memory state, while the guest has DMA to it behind the IOMMU. Serve `pci_devices` scale sets trusted repositories only. A vTPM carries nothing across jobs.

### Secure boot hazard

The secure-boot firmware descriptors require SMM, so `secure_boot` turns it on, and plain `efi` leaves it off. Under nested KVM, SMM can hang the guest kernel at ExitBootServices; the instance then never reaches sshd. Use `secure_boot` only on hosts that are not themselves guests.

## How it behaves

- **Ownership.** Domains are listed by `name_prefix`. A domain or volume is ours when it carries our `name_prefix`. Domains match by their metadata prefix; Update, Decrease and orphan reaping all use that rule. Volumes carry no metadata, so they match by a tag derived from the prefix in their
  name: Decrease deletes a volume only under a minted name, and with no domain
  it removes only minted names. Update reports only our domains, all as
  running, except those whose lease ran out under an earlier daemon (see
  Leftover VMs); a stopped or paused domain is removed only when the caller runs
  Heartbeat (forgehand with a heartbeat function, or the runner with
  `FF_USE_FLEETING_ACQUIRE_HEARTBEATS`), which fails and leads to Decrease.
  Update also deletes our volumes that have no domain and no create in
  flight, and never reports them. An NVRAM volume belongs to the domain
  named by its name minus `.nvram`, so a live instance's NVRAM is never swept.
- **Keys.** With `use_static_credentials` false, one ed25519 key is generated
  at Init; its public half is seeded into each guest as an SMBIOS credential and
  the private half is returned in ConnectInfo. The key is per plugin process
  and is seeded as `ssh.authorized_keys.<connector_config.username>` (`root`
  when empty). With it true nothing is seeded
  and `connector_config` passes through, so the base image must trust that key.
- **Guest.** The base image boots with legacy BIOS on x86-64 with a virtio disk
  and NIC, and needs systemd to import the credential. The QEMU guest agent is
  needed only off a libvirt-managed network: the address comes from the agent
  first and from libvirt's DHCP leases when the agent yields none. Never
  overwrite the base volume while instances run on overlays of it: upload a
  new volume name, change
  `base_volume_name`, and let old instances drain. systemd's stock
  `provision.conf` imports only `ssh.authorized_keys.root`, so a non-root SSH
  account needs a oneshot unit that imports its own credential and writes the
  file before sshd starts (shown for `username = "runner"`):

  ```ini
  [Unit]
  DefaultDependencies=no
  After=local-fs.target
  Before=ssh.socket sshd.service

  [Service]
  Type=oneshot
  RemainAfterExit=yes
  ImportCredential=ssh.authorized_keys.runner
  ExecStart=/bin/sh -c 'install -d -m 700 -o runner -g runner /home/runner/.ssh && install -m 600 -o runner -g runner "$CREDENTIALS_DIRECTORY/ssh.authorized_keys.runner" /home/runner/.ssh/authorized_keys'

  [Install]
  WantedBy=multi-user.target
  ```

- **Address and health.** ConnectInfo waits up to two minutes for the agent's
  address (or, failing that, the DHCP lease) on the interface carrying the
  domain's MAC (IPv4 first, then global IPv6; never loopback or link-local),
  so bridges and container networks in
  the guest are ignored. It then waits within the same two minutes for the SSH
  port (`protocol_port`) to accept connections. Heartbeat needs a running domain
  and an open SSH port, and with `reap_after` a renewed lease.
- **Connection.** The libvirt connection is redialed on the next call after
  libvirtd drops it, or after a call fails with `client socket is closed`,
  which libvirt can report while the socket itself stays open. The failed
  call is not retried. An outage logs one warning.
- **Removal.** Decrease destroys the domain and deletes the volume, and treats
  missing ones as done.

## Testing

`just test` needs no hypervisor. `just integration` runs fleeting's provisioning harness against a real libvirt host and skips unless `FLEETING_LIBVIRT_BASE_VOLUME` is set; CONTRIBUTING lists the other variables.

## Support

Supported on a best-effort basis by its maintainer. Report bugs in the project's [issues](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/issues) and vulnerabilities as SECURITY.md describes.

Releases are 0.x. A minor release (0.2) may rename, remove or change a `plugin_config` key; a patch release (0.1.x) never does. Each break is listed in that release's notes with the change to make.

## Contributing

Issues and changes are welcome on either forge:

- GitLab (canonical): https://gitlab.com/dunn.dev/fleeting-plugin-libvirt
- GitHub (mirror): https://github.com/andrewdunndev/fleeting-plugin-libvirt

GitHub pull requests land through GitLab; the mirror then marks them merged.
