# Operations

For the first setup, see the [README](../README.md#set-it-up). For the keys, see [Configuration](configuration.md).

## Guest image

The base image is the disk that every VM starts from. It needs:

- Linux for x86-64, with drivers for a virtio disk and network card.
- To boot with the `firmware` you set: BIOS, or [UEFI](configuration.md#uefi-and-secure-boot).
- systemd 252 or newer, and an SSH server that starts at boot. The plugin hands its SSH public key to systemd in the guest, which writes it to `/root/.ssh/authorized_keys`. **If that file is already in the image, systemd leaves it alone** and the login fails, so delete it from the image.
- To get its address by DHCP from a network that libvirt manages. On any other network, install `qemu-guest-agent`, which tells libvirt the address.

What jobs need depends on the runner's executor, which is how it runs a job:

- `instance` runs the job directly in the VM. It needs Git, and the `gitlab-runner` program if jobs use artifacts or cache.
- `docker-autoscaler` runs the job in a container in the VM. It needs the `docker` command and a running Docker Engine that the SSH user may use. With Podman, install `podman-docker` and enable Podman's API socket. Set a default image as well; GitLab's [Docker Autoscaler page](https://docs.gitlab.com/runner/executors/docker_autoscaler/) has a full example.

To update the image, never overwrite the volume while VMs run: their disks are built on it and would break. Add the new image under a new name, change `base_volume_name` and restart the runner. Delete the old volume when no VM uses it.

### Log in as another user

systemd writes the key for `root` only. For another user, put a unit like this in the image. It is for `username = "runner"`; replace `runner` everywhere for another name. This unit needs systemd 254 or newer. Save it as `/etc/systemd/system/ssh-key-runner.service`:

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

Then, in the image:

```sh
systemctl enable ssh-key-runner.service
```

To use a key that the image already trusts instead, set `use_static_credentials = true` and `key_path` in `connector_config`. The plugin then hands no key to the VM.

## SELinux hosts

On a server where SELinux is enforcing, libvirt's daemon may not read the process details of a system service, and it refuses a client that it cannot identify. GitLab's package runs the runner as such a service, so its log says `Cannot find start time for pid`. This needs no change to the SELinux policy: run the runner as a systemd user service, under an account of its own that stays active without a login. forgehand and the reaper below are set up like this too.

Do steps 1 to 3 of the [README](../README.md#set-it-up), with `config.toml` in the current directory. Do not put its `[[runners]]` part in `/etc/gitlab-runner/config.toml`: the package's service would use it too. That service can stay for other runners.

Make the account `vm-runner`. **Its group `libvirt` gives it as much power as root**, so do not run jobs of the `shell` executor under it. `glr` runs a command as that account:

```sh
sudo useradd --system --create-home --home-dir /var/srv/vm-runner --groups libvirt vm-runner
sudo loginctl enable-linger vm-runner
sudo systemctl start user@$(id -u vm-runner).service
glr() { sudo -H -u vm-runner XDG_RUNTIME_DIR=/run/user/$(id -u vm-runner) "$@"; }
glr mkdir -p /var/srv/vm-runner/.gitlab-runner /var/srv/vm-runner/.config/systemd/user
sudo install -o vm-runner -m 0600 config.toml /var/srv/vm-runner/.gitlab-runner/
rm config.toml
```

Install the [unit](../examples/gitlab-runner.service) and the plugin, and start the runner:

```sh
curl -fO https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/raw/main/examples/gitlab-runner.service
sudo install -o vm-runner -m 0644 gitlab-runner.service /var/srv/vm-runner/.config/systemd/user/
glr gitlab-runner fleeting install
glr gitlab-runner fleeting list
glr systemctl --user enable --now gitlab-runner
```

Then [check that it works](../README.md#check-that-it-works). This shows the log:

```sh
sudo journalctl _SYSTEMD_USER_UNIT=gitlab-runner.service -n 50
```

To upgrade the plugin, or after a change to the configuration, define `glr` again if this is a new shell. The restart ends the jobs that are running:

```sh
glr gitlab-runner fleeting install --upgrade
glr systemctl --user restart gitlab-runner
```

## What the plugin deletes

- It deletes only VMs and volumes that it made under its own `name_prefix`. It recognizes a VM by a mark in libvirt's metadata, and a volume by its name, `<prefix><tag>-<id>`, where the tag is computed from the prefix.
- It deletes nothing when it starts or stops. While it runs, it deletes its volumes that no longer have a VM. With `reap_after`, a runner that starts again keeps the VMs whose lease is still valid and deletes those whose lease ran out.
- The runner decides when a VM goes. GitLab Runner removes a VM after its job. When it starts, it also removes the VMs that an earlier run left under the same `name_prefix`, unless you turn on its [state storage](https://docs.gitlab.com/runner/configuration/advanced-configuration/#the-runnersautoscalerstate_storage-section).
- A VM that is stopped or paused still counts as running until the runner checks its health. forgehand does so, and GitLab Runner does with the feature flag `FF_USE_FLEETING_ACQUIRE_HEARTBEATS`. The check needs a running VM and an open SSH port.

## Keys, addresses and connections

- **SSH key.** Without `use_static_credentials`, the plugin makes a new key each time it starts, and keeps it in memory. After a restart it cannot log in to VMs from before.
- **Address.** For up to two minutes, the plugin waits for the VM to have an address and an open SSH port. It asks the guest agent first, then libvirt's DHCP leases, and only for the VM's own network card. It prefers IPv4.
- **libvirt restarts.** When the connection to libvirt drops, the plugin logs one warning and connects again on its next call. The call that failed is not repeated.

## Leftover VMs

A VM does not depend on the runner that asked for it. If the runner dies and does not come back, its VMs keep running. The `reap` command of the plugin deletes them, if you set `reap_after`:

![Every five minutes reap checks each VM and removes it only when its lease has run out and its daemon is gone; every other VM is kept.](../diagrams/reap.svg)

`reap` waits one more minute after a lease has run out. It never removes a VM without a lease, such as one made while `reap_after` was unset.

A lease is a note on the VM that says which process it belongs to and until when. `reap_after` is its length. While the timer below runs, a leftover VM is gone at most `reap_after` plus six minutes after its runner died.

### Choose `reap_after`

- **GitLab Runner:** `"15m"`. It cannot take up a job again after a restart, so the job is lost anyway.
- **forgehand:** your longest job plus 30 minutes, so `"6h30m"` at GitHub's default limit of 360 minutes. A forgehand job goes on without the daemon, and nothing renews the lease meanwhile. The 30 minutes cover the time until a job starts, for forgehand 0.3.0 or newer. If you raise its `listen_timeout` or `idle_timeout`, raise `reap_after` by as much. With an older forgehand, a job that starts late can be cut off.

Add the key to `plugin_config` and restart the runner.

### Install the timer

One timer serves every runner entry and scale set on the server. It runs under an account of its own, as a user service because of [SELinux](#selinux-hosts). Do not use forgehand's account: if its user manager died, both would stop.

Copy the plugin to where that account can read it. Replace `PLUGIN` with the path that `gitlab-runner fleeting list` printed when you installed the plugin. With forgehand alone, `PLUGIN` is the `plugin` file of that version under its `FLEETING_PLUGIN_PATH`:

```sh
sudo install -m 0755 PLUGIN /usr/local/bin/fleeting-plugin-libvirt
```

Then make the account, and install the [service](../examples/fleeting-plugin-libvirt-reap.service) and the [timer](../examples/fleeting-plugin-libvirt-reap.timer):

```sh
curl -fO https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/raw/main/examples/fleeting-plugin-libvirt-reap.service
curl -fO https://gitlab.com/dunn.dev/fleeting-plugin-libvirt/-/raw/main/examples/fleeting-plugin-libvirt-reap.timer
sudo useradd --system --create-home --home-dir /var/srv/vm-reap --groups libvirt vm-reap
sudo loginctl enable-linger vm-reap
sudo systemctl start user@$(id -u vm-reap).service
sudo -u vm-reap mkdir -p ~vm-reap/.config/systemd/user
sudo install -o vm-reap -m 0644 fleeting-plugin-libvirt-reap.service fleeting-plugin-libvirt-reap.timer ~vm-reap/.config/systemd/user/
sudo -u vm-reap XDG_RUNTIME_DIR=/run/user/$(id -u vm-reap) systemctl --user enable --now fleeting-plugin-libvirt-reap.timer
```

To see that it works, run it once by hand:

```sh
sudo -u vm-reap /usr/local/bin/fleeting-plugin-libvirt reap
```

It prints a line for each VM it deletes, and for each VM of the plugin without a lease. It prints nothing when there is nothing to do, and exits with 1 when it could not judge or delete a VM. For another libvirt socket, add `-uri` with [its address](configuration.md#another-libvirt-socket).

When a run of the timer fails, the service stays in the state `failed` until a later run succeeds, and what `reap` printed is in the server's journal. Nothing else reports it. To look at the state and the journal:

```sh
sudo -u vm-reap XDG_RUNTIME_DIR=/run/user/$(id -u vm-reap) systemctl --user status fleeting-plugin-libvirt-reap.service
sudo journalctl _SYSTEMD_USER_UNIT=fleeting-plugin-libvirt-reap.service
```

After an upgrade of the plugin, copy it again with the first command.

**Before you go back to a plugin older than 0.3.0, disable the timer.** An older plugin takes over VMs with a lease but does not renew it, so the reaper would delete VMs in use:

```sh
sudo -u vm-reap XDG_RUNTIME_DIR=/run/user/$(id -u vm-reap) systemctl --user disable --now fleeting-plugin-libvirt-reap.timer
```

### What it leaves alone

- The VMs of a runner that is alive, even if its plugin died, because their jobs may still run.
- VMs whose runner it cannot see: one in a container, which has process numbers of its own, or one hidden by the `hidepid` option of `/proc`. It says so and exits with 1. A runner that starts later leaves them out too, with a warning. Delete such a VM yourself once no job uses it: `sudo virsh destroy NAME`.
- VMs with a lease that it cannot read, for example after an edit by hand.
- Volumes without a VM. The next plugin with the same `name_prefix` deletes them.
