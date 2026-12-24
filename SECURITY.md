# Security

fleeting-plugin-libvirt creates and destroys virtual machines and their disks
through the libvirt API, and seeds an SSH public key into each guest. This
document says how to report a problem and what is in scope.

## Reporting a vulnerability

Email **andrew@dunn.dev** with the subject line
`[SECURITY] fleeting-plugin-libvirt`. Include:

- The version affected (commit SHA or tag).
- A description of the issue and its impact.
- Steps to reproduce, where applicable.
- Whether you intend to disclose publicly, and any timeline you prefer.

I will acknowledge receipt within seven days, then aim to ship a fix or agree a
disclosure date within thirty days. Please do not open a public issue first.

Until 1.0, only the latest release gets security fixes.

## In scope

- Destroying or deleting a domain or volume that the plugin did not create under
  its `name_prefix`, or, with `reap`, one whose lease is valid or whose daemon
  is still running.
- Leaking the generated private key through logs, errors or the domain XML.
- Starting a VM without taking `lock_file`, checking the memory limits or
  running `admit_command` when they are configured.
- Command execution beyond `admit_command` as the operator wrote it.

## Out of scope

- Vulnerabilities in libvirt, QEMU, fleeting or GitLab Runner. Report those to
  their maintainers.
- Issues that need an attacker who already controls the host, the libvirt
  socket or the plugin configuration.
- Theoretical issues without a concrete attack path.

## Run it safely

- The account that runs the plugin has libvirt's system socket, which is as
  good as root on the host. Protect it, and the plugin configuration, as you
  would root.
- Guest SSH host keys are not verified. The guest network must stop guests
  taking each other's address:
  [Guest network](docs/configuration.md#guest-network) has the configuration
  and its limits.
- A device passed through with `pci_devices` can carry state between jobs:
  [PCI devices](docs/configuration.md#pci-devices).
