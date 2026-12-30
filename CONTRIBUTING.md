# Contributing to fleeting-plugin-libvirt

fleeting-plugin-libvirt is a personal project; contributions are welcome, and
the bar is whether they make clones of one base volume safer to create, find
and delete.

Issues and changes are welcome on either forge:

- GitLab (canonical): https://gitlab.com/dunn.dev/fleeting-plugin-libvirt
- GitHub (mirror): https://github.com/andrewdunndev/fleeting-plugin-libvirt

GitHub pull requests land through GitLab; the mirror then marks them merged.

## Development environment

`mise install` provides Go, just and golangci-lint at the pinned versions. No
hypervisor is needed: tests run against a fake of the small `Client` interface.

```
just check   lint, vet, and the unit tests with the race detector
just build   writes bin/fleeting-plugin-libvirt
```

To run that build, set `plugin` to its path.

Run `just check` before opening a merge request. CI runs the same command. The slow suites are apart from it: `just integration`, and the CI jobs `libvirtd` and `vm-suite`.

`just integration` runs fleeting's provisioning harness against a real libvirt host and skips unless `FLEETING_LIBVIRT_BASE_VOLUME` is set. It also reads `FLEETING_LIBVIRT_URI`, `FLEETING_LIBVIRT_POOL` (`images`), `FLEETING_LIBVIRT_NAME_PREFIX` (`itest-`), `FLEETING_LIBVIRT_NETWORK` (`default`) and `FLEETING_LIBVIRT_SSH_USERNAME` (`root`). The base volume must boot a guest that accepts that SSH login; the test creates and deletes up to three instances, and a failed run removes the instances it created under the name prefix, so the prefix must not match anything else on the host. A run stopped by the test timeout cannot clean up; remove its `itest-` domains and volumes by hand. The CI job `vm-suite` runs the same test on nested VMs, and then forgehand's, through `scripts/vm-suite.sh`, which is only for a throwaway machine. Between the two it runs `TestFilterAndTPM`, which boots a VM behind the `clean-traffic` filter and one with a TPM.

CI does not cover `pci_devices`, which needs a real device, or `secure_boot`, whose guest can hang under nested virtualization. Unit tests check the XML for both. Try a change to either on a real server. Before each new minor version, a release candidate runs a job with a passed-through device on a real server.

Setting `FLEETING_LIBVIRT_LIBVIRTD` to a libvirtd binary makes `just test` start two private libvirtds on temporary sockets, the first proxying to the second, kill each under concurrent calls and check that the client redials. It also writes and reads back VM leases through libvirt's test driver. The CI job `libvirtd` runs it as root.

## Conventions

- Errors say what to do next, not only what went wrong.
- The plugin deletes only what it created under its `name_prefix`, and never at Init or
  Shutdown. The `reap` subcommand crosses prefixes, but removes only a VM whose
  lease ran out and whose daemon is gone.
- Each `plugin_config` key has one row in `docs/configuration.md`, and the quick
  start uses the image that `scripts/vm-suite.sh` boots. Tests check both.
- The README names the minor version, such as `:0.6`. Change it before you tag a
  new minor version, or the tag's pipeline fails. A candidate such as
  `v0.7.0-rc.1` needs no change, and moves neither `:latest` nor `:0.7`.
- Comments are sparse and explain why, never history.
- Tests assert something that fails when the behavior breaks; check a new test
  by breaking the code under it.
