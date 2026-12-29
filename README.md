![hero](hero.svg)

# fleeting-plugin-libvirt

[![pipeline](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/badges/main/pipeline.svg)](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/pipelines)
[![license](https://img.shields.io/badge/license-MIT-green)](LICENSE)
![built with GitLab](https://img.shields.io/badge/built_with-GitLab-FC6D26?logo=gitlab)

This plugin gives each [GitLab Runner](https://docs.gitlab.com/runner/) job its own virtual machine on your Linux server, and deletes the machine when the job is done. It works through libvirt, the usual VM manager on Linux, and through [fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting), GitLab Runner's interface for creating machines on demand. [forgehand](https://gitlab.com/dunn.dev/forgehand), which runs GitHub Actions jobs, can use it too.

![Everything is on one host: the plugin asks libvirt for a VM whose disk is a copy-on-write layer over one shared base image, and the runner reaches that VM over SSH.](diagrams/one-host.svg)

A VM starts quickly, because the base image is not copied.

## Is it for you

Yes, if you have a Linux server with KVM and want every job to start on a clean machine. Know these limits first:

- GitLab Runner and libvirt must run on the same x86-64 server. The plugin does not connect to a remote libvirt, and releases are for linux/amd64 only.
- **Access to libvirt's system socket is as good as root on the server.** Whoever controls the account that runs the plugin, or its configuration, controls the server.
- GitLab Runner does not check the SSH host key of a VM. If you run jobs you do not trust, [set a network filter](docs/configuration.md#guest-network), so that one VM cannot pose as another.
- On a server where SELinux is enforcing, as on Fedora and RHEL, libvirt refuses the runner that GitLab's package starts. Follow the steps below up to step 3, then [SELinux hosts](docs/operations.md#selinux-hosts).

## What you need

- KVM: `/dev/kvm` exists.
- libvirt with its QEMU driver, and the `virsh` command. On Fedora, run `sudo dnf install libvirt` and restart the server, which starts libvirt's sockets. The socket `/var/run/libvirt/libvirt-sock` must exist. If it does not, but `virsh` works, run `sudo systemctl enable --now virtproxyd.socket`.
- GitLab Runner 16.11 or newer, installed from its [Linux package](https://docs.gitlab.com/runner/install/linux-repository/), so that it runs as a system service. GitLab has no package repository for the newest Fedora at first. Then [install the RPM files by hand](https://docs.gitlab.com/runner/install/linux-manually/).
- 8 GiB of free memory for the setup below, which runs up to two VMs of 4 GiB.

## Set it up

**1. Put a base image where libvirt finds it.** libvirt keeps disks in a storage pool, here a directory. This makes a pool named `ci` and adds the Fedora image that the project's own tests boot, a download of about 600 MB. Go on only if the check prints `OK`:

```sh
sudo virsh pool-define-as ci dir --target /var/lib/libvirt/images/ci
sudo virsh pool-build ci
sudo virsh pool-autostart ci
sudo virsh pool-start ci

curl -fLO https://download.fedoraproject.org/pub/fedora/linux/releases/45/Cloud/x86_64/images/Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2
echo "50bdc5e70f6a24f540932d15411c1c6ae9fcfa40fb990d876d83c5cc823b2ad0  Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2" | sha256sum --check &&
sudo install -m 0644 Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2 /var/lib/libvirt/images/ci/
sudo virsh pool-refresh ci
```

**2. Check the network.** The VMs use libvirt's network `default`:

```sh
sudo virsh net-list --all
```

If `default` is not active, start it:

```sh
sudo virsh net-start default
sudo virsh net-autostart default
```

**3. Configure GitLab Runner.** In GitLab, [create a runner](https://docs.gitlab.com/ci/runners/runners_scope/#create-a-project-runner-with-a-runner-authentication-token) with the tag `libvirt` and copy its token. Put this in `/etc/gitlab-runner/config.toml`, and replace `url` if you do not use gitlab.com, and `token`. If the file already has runners, add only the part from `[[runners]]` on, and raise your `concurrent` by 2. If SELinux is enforcing (`getenforce` prints `Enforcing`), save it as `config.toml` in the current directory instead.

```toml
concurrent = 2

[[runners]]
  name = "libvirt"
  url = "https://gitlab.com"
  token = "REPLACE_WITH_YOUR_TOKEN"
  executor = "instance"
  builds_dir = "/root/builds" # in the VM
  cache_dir = "/root/cache"   # in the VM

  [runners.autoscaler]
    plugin = "registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.5"
    capacity_per_instance = 1 # one job at a time in a VM
    max_use_count = 1         # and never a second one
    max_instances = 2         # the most VMs at once
    instance_ready_command = "true"

    [runners.autoscaler.plugin_config]
      pool_name = "ci"
      base_volume_name = "Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2"
      name_prefix = "ci-" # different for each [[runners]] entry on this server
      firmware = "bios"

    [runners.autoscaler.connector_config]
      username = "root"

    [[runners.autoscaler.policy]]
      idle_count = 0 # VMs kept ready for the next job
```

Keep `capacity_per_instance = 1` and `max_use_count = 1`. Without `max_use_count`, GitLab Runner uses a VM again for the next job.

**4. Install the plugin and restart.** If SELinux is enforcing, do [these steps](docs/operations.md#selinux-hosts) instead. Otherwise, install it as the user that the service runs as. The packaged service runs as root, and it does not see a plugin that you installed as yourself.

```sh
sudo -H gitlab-runner fleeting install
sudo -H gitlab-runner fleeting list
sudo gitlab-runner restart
```

`fleeting list` prints the path of the installed plugin.

## Check that it works

Run this job in a project that may use the runner. The base image has no Git, so the job skips the checkout:

```yaml
hello:
  tags: [libvirt]
  variables:
    GIT_STRATEGY: none
  script:
    - cat /etc/os-release
```

While it runs, a VM whose name starts with `ci-` is listed, and the runner's log has a line `instance created`:

```sh
sudo virsh list
sudo journalctl -u gitlab-runner -n 50
```

If you followed [SELinux hosts](docs/operations.md#selinux-hosts), read the log with the command given there.

The job prints `Fedora Linux`. Soon after it ends, the VM is gone.

For real jobs, use an image that has Git and the tools that your jobs need. To run each job in a container inside its VM, use the `docker-autoscaler` executor, which needs a running Docker Engine in the image. [Guest image](docs/operations.md#guest-image) has both. [Configuration](docs/configuration.md) lists every key: CPU, memory and disk size, limits for several runners on one server, UEFI, TPM and PCI devices.

## When it does not work

The runner's log names the problem. Look for these words:

| The log says | What to do |
|---|---|
| `plugin not found` | The plugin was installed as another user. Repeat step 4. |
| `Cannot find start time for pid` | SELinux keeps libvirt from identifying the runner. See [SELinux hosts](docs/operations.md#selinux-hosts). |
| `connecting to qemu:///system` | The socket does not exist, or the runner may not use it. See [What you need](#what-you-need). |
| `base volume` | Compare `pool_name` and `base_volume_name` with `sudo virsh vol-list ci`. After you add a file, run `sudo virsh pool-refresh ci`. |
| `starting domain` | A domain is libvirt's word for a VM. Check that the network is active and `/dev/kvm` exists, then read the VM's log in `/var/log/libvirt/qemu`. |
| `no address for` | The VM did not boot, often because `firmware` does not match the image, or it got no address from the network. Watch it with `sudo virsh console NAME`. |
| `ssh port of` ... `not open` | The VM has an address, but no SSH server answers. Check that the image starts `sshd`. |
| `unable to authenticate` | The VM did not take the plugin's SSH key. See [Guest image](docs/operations.md#guest-image). |
| `creates held for` | An earlier refusal, named at the end of the line, makes the plugin wait. See [Holds after a refusal](docs/configuration.md#holds-after-a-refusal). |

## Use with forgehand

Start from forgehand's [example configuration](https://gitlab.com/dunn.dev/forgehand/-/blob/main/examples/forgehand.toml), which already has this plugin's keys. It logs in as `runner`, which a stock image does not accept: set `username = "root"`, or [prepare the image for that user](docs/operations.md#log-in-as-another-user). Its `name_prefix` must differ from every `[[runners]]` entry on the same server.

## Upgrade

The version in `plugin` means the newest release of that minor version. This installs it. The restart ends the jobs that are running:

```sh
sudo -H gitlab-runner fleeting install --upgrade
sudo gitlab-runner restart
```

On an [SELinux host](docs/operations.md#selinux-hosts), use the commands given there.

A new minor version, such as 0.5, may rename, change or remove a key. Read its [release notes](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/releases) before you change the version in `plugin`. A patch release never does this. If you use the [reaper](docs/operations.md#leftover-vms), copy the new plugin for it too.

Releases from 0.2.1 on are signed with the key below. For an older one, use the command in that tag's README. To check a release with [cosign](https://docs.sigstore.dev/cosign/system_config/installation/):

```sh
cosign verify \
  --key https://gitlab.com/dunn.dev/pipeline/-/raw/main/containers/estate.pub \
  --insecure-ignore-tlog=true \
  registry.gitlab.com/dunn.dev/fleeting-plugin-libvirt:0.5
```

cosign warns about the transparency log, a public record of signatures, because these signatures are not entered there.

From 0.5.0 on, a release also has provenance, the signed record of which commit and which CI job built the plugin, and an SBOM, the list of its dependencies, `plugin.sbom.json` on the release page. Both cover the plugin file, not the image around it. To check the installed file, replace PATH with the path that `fleeting list` printed, and set `VERSION` to the release's tag:

```sh
VERSION=v0.5.0
curl -fLO "https://gitlab.com/api/v4/projects/dunn.dev%2Ffleeting-plugin-libvirt/packages/generic/provenance/$VERSION/plugin.bundle"
sudo cat PATH > plugin
cosign verify-blob-attestation plugin --bundle plugin.bundle --type slsaprovenance1 \
  --key https://gitlab.com/dunn.dev/pipeline/-/raw/main/containers/estate.pub \
  --insecure-ignore-tlog=true
```

It prints `Verified OK`.

## Help

One maintainer supports this project as time allows. Report a bug in the [issues](https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/issues), and a vulnerability as [SECURITY.md](SECURITY.md) says. To build, test or change the plugin, read [CONTRIBUTING.md](CONTRIBUTING.md). The license is [MIT](LICENSE).
