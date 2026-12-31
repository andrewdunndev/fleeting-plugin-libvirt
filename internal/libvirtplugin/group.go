package libvirtplugin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const (
	connectWait  = 2 * time.Minute
	pollInterval = time.Second
	dialTimeout  = 5 * time.Second
)

var (
	dialContext  = (&net.Dialer{}).DialContext
	admitTimeout = 2 * time.Minute
	// admitOutputWait bounds the wait for the output of admit_command once it
	// has exited or been killed.
	admitOutputWait = 5 * time.Second
)

// InstanceGroup implements fleeting's provider.InstanceGroup over libvirt.
type InstanceGroup struct {
	Config

	cfgErr   error
	log      hclog.Logger
	settings provider.Settings
	client   Client
	connect  func(uri string) (Client, error)

	privatePEM []byte
	authorized string
	credential string
	// daemon is set with reap_after.
	daemon daemon

	mu       sync.Mutex
	inflight map[string]struct{}
	// reserved holds the pool addresses a create in this process has claimed.
	reserved map[string]struct{}
	// groupPeers maps each pool address to the members of its IOMMU group.
	groupPeers map[string][]string
	// A refusal closes creates until holdUntil. Only a lock timeout or a killed
	// admit_command doubles the window each time; every other refusal holds a
	// flat refusalBackoff. held is the refusal that opened it.
	holdUntil time.Time
	holdSteps int
	held      error
}

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	if g.cfgErr != nil {
		return provider.ProviderInfo{}, g.cfgErr
	}
	if err := g.normalize(); err != nil {
		return provider.ProviderInfo{}, err
	}
	g.log = log
	g.settings = settings
	g.inflight = map[string]struct{}{}
	g.reserved = map[string]struct{}{}
	if g.reapAfter > 0 {
		d, err := findDaemon(os.Getppid())
		if err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("plugin_config.reap_after: identifying the daemon that started the plugin: %w; it must run in the plugin's PID namespace with /proc readable, or unset reap_after", err)
		}
		g.daemon = d
	}

	if !settings.UseStaticCredentials {
		priv, pub, err := generateKey()
		if err != nil {
			return provider.ProviderInfo{}, err
		}
		g.privatePEM, g.authorized = priv, pub
		g.credential = credentialPrefix + cmp.Or(settings.Username, "root")
		if strings.ContainsAny(g.credential, "= \t\r\n") {
			return provider.ProviderInfo{}, fmt.Errorf("connector_config.username %q must not contain '=' or whitespace", settings.Username)
		}
	}

	connect := g.connect
	if connect == nil {
		connect = dialLibvirt
	}
	client, err := connect(g.URI)
	if err != nil {
		return provider.ProviderInfo{}, err
	}
	if lc, ok := client.(*libvirtClient); ok {
		lc.log = log
	}
	if _, err := client.BaseVolume(ctx, g.PoolName, g.BaseVolumeName); err != nil {
		_ = client.Close()
		return provider.ProviderInfo{}, fmt.Errorf("base volume %q in pool %q: %w; check plugin_config.pool_name and base_volume_name, and refresh the pool if the volume is new", g.BaseVolumeName, g.PoolName, err)
	}
	if g.Firmware == firmwareEFI {
		if v, err := client.LibVersion(ctx); err != nil {
			_ = client.Close()
			return provider.ProviderInfo{}, fmt.Errorf("reading the libvirt version for plugin_config.firmware: %w", err)
		} else if v < minEFILibvirt {
			_ = client.Close()
			return provider.ProviderInfo{}, fmt.Errorf("plugin_config.firmware \"efi\" needs libvirt 9.2.0 or newer, the host has %d.%d.%d", v/1000000, v/1000%1000, v%1000)
		}
	}
	if g.NVRAMTemplate != "" {
		tmpl, err := client.BaseVolume(ctx, g.PoolName, g.NVRAMTemplate)
		if err != nil {
			_ = client.Close()
			return provider.ProviderInfo{}, fmt.Errorf("nvram template %q in pool %q: %w; check plugin_config.nvram_template, and refresh the pool if the volume was just added", g.NVRAMTemplate, g.PoolName, err)
		}
		if tmpl.Format != "qcow2" {
			_ = client.Close()
			return provider.ProviderInfo{}, fmt.Errorf("nvram template %q has format %q; plugin_config.nvram_template must be a qcow2 volume, the format the loader is steered to (convert with qemu-img convert -f raw -O qcow2 <in> <out>)", g.NVRAMTemplate, tmpl.Format)
		}
	}
	if g.TPM || len(g.PCIDevices) > 0 {
		if err := g.checkHardware(ctx, client); err != nil {
			_ = client.Close()
			return provider.ProviderInfo{}, err
		}
	}
	if g.NWFilter != "" {
		if err := client.NWFilterExists(ctx, g.NWFilter); err != nil {
			_ = client.Close()
			return provider.ProviderInfo{}, fmt.Errorf("nwfilter %q: %w; check plugin_config.nwfilter against virsh nwfilter-list", g.NWFilter, err)
		}
	}
	g.client = client

	return provider.ProviderInfo{
		ID:      "libvirt/" + g.PoolName + "/" + g.NamePrefix,
		MaxSize: g.maxSize(),
	}, nil
}

func (g *InstanceGroup) track(name string) {
	g.mu.Lock()
	g.inflight[name] = struct{}{}
	g.mu.Unlock()
}

func (g *InstanceGroup) untrack(name string) {
	g.mu.Lock()
	delete(g.inflight, name)
	g.mu.Unlock()
}

func (g *InstanceGroup) isInflight(name string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.inflight[name]
	return ok
}

// After a refusal Increase answers from the last refusal, without running
// admit_command, for refusalBackoff: waiting for room is normal, and a longer
// hold would leave freed room idle. Only after a lock timeout or a killed
// admit_command, which held up everyone at lock_file, does the hold double each
// time, up to refusalBackoffMax. A successful create resets that.
var refusalBackoff = 15 * time.Second

const refusalBackoffMax = 5 * time.Minute

var (
	errAdmissionRefused = errors.New("admission refused")
	errAdmitKilled      = errors.New("admit_command did not finish")
	errNoDevice         = errors.New("no free device in plugin_config.pci_devices; VMs hold all that are usable: wait for one to end, add an address, or lower max_instances")
)

func (g *InstanceGroup) newName() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return g.NamePrefix + prefixTag(g.NamePrefix) + "-" + hex.EncodeToString(b[:]), nil
}

// Update reports our domains only, all as Running: Decrease is the only path
// that removes an instance, and it is reached when a failing Heartbeat is
// consulted. The exception is an instance whose lease ran out under an earlier
// daemon, see keepLease. Our volumes with no domain and no create in flight are deleted
// here, best effort.
func (g *InstanceGroup) Update(ctx context.Context, fn func(instance string, state provider.State)) error {
	vols, err := g.client.ListVolumes(ctx, g.PoolName)
	if err != nil {
		return fmt.Errorf("listing volumes: %w", err)
	}
	// A volume untracked here has finished its create, so its domain is
	// already visible to the listing that follows.
	var settled []string
	for _, v := range vols {
		if g.ownsName(v) && !g.isInflight(domainOfVolume(v)) {
			settled = append(settled, v)
		}
	}
	doms, err := g.client.ListDomains(ctx, g.NamePrefix)
	if err != nil {
		return fmt.Errorf("listing domains: %w", err)
	}
	seen := map[string]bool{}
	for _, d := range doms {
		if !g.ownsDomain(d) {
			continue
		}
		seen[d.Name] = true
		state, err := g.keepLease(ctx, d)
		if err != nil {
			return err
		}
		if state != "" {
			fn(d.Name, state)
		}
	}
	for _, v := range settled {
		if seen[domainOfVolume(v)] {
			continue
		}
		if err := g.client.DeleteVolume(ctx, g.PoolName, v); err != nil && !errors.Is(err, ErrNotFound) {
			g.log.Warn("deleting orphan volume", "volume", v, "err", err)
			continue
		}
		g.log.Info("deleted orphan volume", "volume", v)
	}
	return nil
}

func (g *InstanceGroup) Increase(ctx context.Context, n int) (int, error) {
	if err := g.heldRefusal(); err != nil {
		return 0, err
	}
	var errs []error
	tried := map[string]bool{}
	created := 0
	for i := 0; i < n; i++ {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := g.createOne(ctx, tried); err != nil {
			errs = append(errs, err)
			if errors.Is(err, errAdmissionRefused) || errors.Is(err, errLockTimedOut) {
				g.holdRefusals(err)
				break
			}
			continue
		}
		created++
		g.mu.Lock()
		g.holdSteps, g.holdUntil, g.held = 0, time.Time{}, nil
		g.mu.Unlock()
	}
	return created, g.partial(created, "increase", errs)
}

func (g *InstanceGroup) heldRefusal() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == nil || !time.Now().Before(g.holdUntil) {
		return nil
	}
	return fmt.Errorf("creates held for %s after a refusal: %w", time.Until(g.holdUntil).Round(time.Second), g.held)
}

func (g *InstanceGroup) holdRefusals(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := refusalBackoff
	if errors.Is(err, errLockTimedOut) || errors.Is(err, errAdmitKilled) {
		for i := 0; i < g.holdSteps && d < refusalBackoffMax; i++ {
			d *= 2
		}
		d = min(d, refusalBackoffMax)
		g.holdSteps++
	}
	g.holdUntil = time.Now().Add(d)
	g.held = err
}

// partial hides errors once some work succeeded: fleeting's gRPC boundary
// drops the count when an error comes with it, so the instances that did
// start would be orphaned from its accounting.
func (g *InstanceGroup) partial(done int, op string, errs []error) error {
	err := errors.Join(errs...)
	if done > 0 && err != nil {
		g.log.Warn("partial "+op, "done", done, "err", err)
		return nil
	}
	return err
}

// createOne makes one instance. tried holds the pool addresses that proved busy
// during this Increase call, so a released reservation is not picked again.
func (g *InstanceGroup) createOne(ctx context.Context, tried map[string]bool) error {
	name, err := g.newName()
	if err != nil {
		return err
	}
	g.track(name)
	defer g.untrack(name)

	if g.LockFile != "" {
		unlock, err := acquireLock(ctx, g.LockFile)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if len(g.MemoryBudgetMiB) > 0 || g.ReservedHostMemoryMiB > 0 {
		if err := g.admitMemory(ctx, name); err != nil {
			return err
		}
	}
	if g.AdmitCommand != "" {
		if err := g.admit(ctx, name); err != nil {
			return err
		}
	}

	var dev string
	if len(g.PCIDevices) > 0 {
		if dev, err = g.claimDevice(ctx, name, tried); err != nil {
			return err
		}
		defer func() { g.releaseDevice(dev) }()
	}

	base, err := g.client.BaseVolume(ctx, g.PoolName, g.BaseVolumeName)
	if err != nil {
		return fmt.Errorf("base volume: %w", err)
	}
	capacity := max(base.CapacityBytes, uint64(g.DiskSizeGiB)<<30)
	volXML, err := volumeXML(name, base, capacity)
	if err != nil {
		return err
	}
	lease, err := g.leaseXML()
	if err != nil {
		return fmt.Errorf("lease for %s: %w", name, err)
	}
	path, err := g.client.CreateVolume(ctx, g.PoolName, name, volXML)
	if err != nil {
		return fmt.Errorf("creating volume %s: %w; check that pool %q is active and has free space", name, err, g.PoolName)
	}

	spec := domainSpec{
		Name: name, Title: g.Title, Prefix: g.NamePrefix,
		Partition: g.ResourcePartition, Network: g.NetworkName, DiskPath: path,
		NWFilter: g.NWFilter, NWFilterParams: g.NWFilterParameters,
		VCPU: g.VCPUCount, MemoryMiB: g.MemoryMiB,
		Firmware: g.Firmware, SecureBoot: g.SecureBoot, TPM: g.TPM,
		LeaseXML: lease,
	}
	if g.NVRAMTemplate != "" {
		tmpl, err := g.client.BaseVolume(ctx, g.PoolName, g.NVRAMTemplate)
		if err == nil {
			spec.NVRAMFormat = tmpl.Format
			spec.NVRAMPath, err = g.cloneNVRAM(ctx, name, tmpl)
		}
		if err != nil {
			g.removeVolumes(ctx, name)
			return fmt.Errorf("nvram for %s: %w", name, err)
		}
	}
	if g.authorized != "" {
		spec.CredentialKey, spec.AuthorizedKey = g.credential, g.authorized
	}
	for {
		spec.PCIAddress = dev
		domXML, err := domainXML(spec)
		if err == nil {
			err = g.client.CreateDomain(ctx, domXML)
		}
		if err == nil {
			break
		}
		if dev == "" || !g.deviceTaken(ctx, dev) {
			g.removeVolumes(ctx, name)
			return fmt.Errorf("starting domain %s: %w; check that network %q is active and the host has /dev/kvm and free memory, then see libvirt's log for this VM, under /var/log/libvirt/qemu", name, err, g.NetworkName)
		}
		tried[dev] = true
		g.releaseDevice(dev)
		dev = ""
		if dev, err = g.claimDevice(ctx, name, tried); err != nil {
			g.removeVolumes(ctx, name)
			return err
		}
	}
	g.log.Info("instance created", "name", name)
	return nil
}

// usedDevices reads every active domain on the connection, ours or not, and
// returns the host PCI addresses their hostdevs name.
func (g *InstanceGroup) usedDevices(ctx context.Context) (map[string]bool, error) {
	docs, err := g.client.ActiveDomainsXML(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing active domains: %w", err)
	}
	used := map[string]bool{}
	for _, doc := range docs {
		addrs, err := parseHostdevAddresses(doc)
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			used[a] = true
		}
	}
	return used, nil
}

// deviceHeld reports whether the address or a member of its IOMMU group is
// named in used.
func (g *InstanceGroup) deviceHeld(addr string, used map[string]bool) bool {
	if used[addr] {
		return true
	}
	for _, p := range g.groupPeers[addr] {
		if used[p] {
			return true
		}
	}
	return false
}

// claimDevice reads the used set and reserves the first free pool address that
// is fit for passthrough, in one critical section. A pool in use is an admission
// refusal, by which a daemon tells a wait for room from a fault. A pool with
// no device in use and none fit is a fault.
func (g *InstanceGroup) claimDevice(ctx context.Context, name string, tried map[string]bool) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	used, err := g.usedDevices(ctx)
	if err != nil {
		return "", err
	}
	busy := false
	var unusable error
	for _, a := range g.PCIDevices {
		if _, held := g.reserved[a]; held || g.deviceHeld(a, used) {
			busy = true
			continue
		}
		if err := checkDevice(ctx, g.client, a); err != nil {
			if ctx.Err() != nil {
				return "", err
			}
			if unusable == nil {
				unusable = err
			} else {
				unusable = fmt.Errorf("%w; %w", unusable, err)
			}
			continue
		}
		// Taken during this Increase and free again: room for the next one.
		if tried[a] {
			busy = true
			continue
		}
		if unusable != nil {
			g.log.Warn("skipping PCI devices", "err", unusable)
		}
		g.reserved[a] = struct{}{}
		return a, nil
	}
	if !busy {
		return "", unusable
	}
	err = fmt.Errorf("%w for %s: %w", errAdmissionRefused, name, errNoDevice)
	if unusable != nil {
		err = fmt.Errorf("%w; not usable: %w", err, unusable)
	}
	return "", err
}

func (g *InstanceGroup) releaseDevice(addr string) {
	g.mu.Lock()
	delete(g.reserved, addr)
	g.mu.Unlock()
}

// deviceTaken reports whether a fresh read of the active domains now names the
// address or a member of its group, which is what makes a failed create a
// busy device and not some other fault.
func (g *InstanceGroup) deviceTaken(ctx context.Context, addr string) bool {
	used, err := g.usedDevices(ctx)
	if err != nil {
		g.log.Warn("rereading devices after failed create", "device", addr, "err", err)
		return false
	}
	return g.deviceHeld(addr, used)
}

// cloneNVRAM copies the template into the domain's own NVRAM volume.
func (g *InstanceGroup) cloneNVRAM(ctx context.Context, domain string, tmpl Base) (string, error) {
	xml, err := nvramXML(nvramName(domain), tmpl.Format, tmpl.CapacityBytes)
	if err != nil {
		return "", err
	}
	return g.client.CloneVolume(ctx, g.PoolName, g.NVRAMTemplate, nvramName(domain), xml)
}

// removeVolumes deletes what a failed create made, even when the create was
// cancelled.
func (g *InstanceGroup) removeVolumes(ctx context.Context, name string) {
	cleanup := context.WithoutCancel(ctx)
	for _, v := range g.volumesOf(name) {
		if derr := g.client.DeleteVolume(cleanup, g.PoolName, v); derr != nil && !errors.Is(derr, ErrNotFound) {
			g.log.Warn("removing volume after failed create", "volume", v, "error", derr)
		}
	}
}

// volumesOf lists the pool volumes an instance may hold.
func (g *InstanceGroup) volumesOf(name string) []string {
	if g.NVRAMTemplate == "" {
		return []string{name}
	}
	return []string{nvramName(name), name}
}

// admit runs admit_command; a non-zero exit refuses this instance. It runs
// under the shared lock, so it is bounded and its whole process group is
// killed at the deadline, which also refuses the instance.
func (g *InstanceGroup) admit(ctx context.Context, name string) error {
	deadline, cancel := context.WithTimeout(ctx, admitTimeout)
	defer cancel()
	cmd := exec.CommandContext(deadline, "/bin/sh", "-c", g.AdmitCommand)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Env = append(os.Environ(),
		"FLEETING_LIBVIRT_NAME="+name,
		"FLEETING_LIBVIRT_MEMORY_MIB="+strconv.Itoa(g.MemoryMiB),
		"FLEETING_LIBVIRT_VCPU_COUNT="+strconv.Itoa(g.VCPUCount),
	)
	cmd.WaitDelay = admitOutputWait
	out, err := cmd.CombinedOutput()
	// ErrWaitDelay is a zero exit with a background process still holding the
	// output.
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	if ctx.Err() != nil {
		return fmt.Errorf("admission for %s: admit_command was killed: %w", name, ctx.Err())
	}
	if deadline.Err() != nil {
		return fmt.Errorf("%w for %s: %w in %s and was killed (%s)", errAdmissionRefused, name, errAdmitKilled, admitTimeout, msg)
	}
	return fmt.Errorf("%w for %s: admit_command: %v (%s)", errAdmissionRefused, name, err, msg)
}

// ownsDomain is the one rule for domains: our metadata prefix.
func (g *InstanceGroup) ownsDomain(d DomainInfo) bool {
	return d.Prefix == g.NamePrefix
}

// Decrease removes an instance whose domain carries our metadata, or, when no
// domain exists, whose name was minted for this prefix. A volume is deleted
// only under a minted name, since volumes carry no metadata.
func (g *InstanceGroup) Decrease(ctx context.Context, instances []string) ([]string, error) {
	doms, err := g.client.ListDomains(ctx, g.NamePrefix)
	if err != nil {
		return nil, fmt.Errorf("listing domains: %w", err)
	}
	listed := map[string]DomainInfo{}
	for _, d := range doms {
		listed[d.Name] = d
	}
	var done []string
	var errs []error
	for _, name := range instances {
		d, hasDomain := listed[name]
		if hasDomain && !g.ownsDomain(d) || !hasDomain && !g.ownsName(name) {
			errs = append(errs, fmt.Errorf("refusing to delete %q: not created under prefix %q", name, g.NamePrefix))
			continue
		}
		if hasDomain {
			if err := g.client.DestroyDomain(ctx, name); err != nil && !errors.Is(err, ErrNotFound) {
				errs = append(errs, fmt.Errorf("destroying domain %s: %w", name, err))
				continue
			}
		}
		if g.ownsName(name) {
			var verr error
			for _, v := range g.volumesOf(name) {
				if err := g.client.DeleteVolume(ctx, g.PoolName, v); err != nil && !errors.Is(err, ErrNotFound) {
					verr = fmt.Errorf("deleting volume %s: %w", v, err)
					break
				}
			}
			if verr != nil {
				errs = append(errs, verr)
				continue
			}
		}
		done = append(done, name)
	}
	return done, g.partial(len(done), "decrease", errs)
}

func (g *InstanceGroup) ConnectInfo(ctx context.Context, instance string) (provider.ConnectInfo, error) {
	info := provider.ConnectInfo{ConnectorConfig: g.settings.ConnectorConfig, ID: instance}
	if !g.settings.UseStaticCredentials {
		info.Key = g.privatePEM
	}
	ctx, cancel := context.WithTimeout(ctx, connectWait)
	defer cancel()
	addr, err := g.waitAddress(ctx, instance)
	if err != nil {
		return info, err
	}
	if err := g.waitPort(ctx, instance, addr); err != nil {
		return info, err
	}
	info.InternalAddr, info.ExternalAddr = addr, addr
	return info, nil
}

// waitPort holds ConnectInfo back until the guest's SSH port accepts a
// connection, so a returned instance is one the connector can reach.
func (g *InstanceGroup) waitPort(ctx context.Context, name, addr string) error {
	for {
		err := g.dialSSH(ctx, addr)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("ssh port of %s at %s not open: %w (last: %v); check that sshd runs in the base image and protocol_port matches", name, addr, ctx.Err(), err)
		case <-time.After(pollInterval):
		}
	}
}

// dialSSH opens and closes one TCP connection to the guest's SSH port.
func (g *InstanceGroup) dialSSH(ctx context.Context, addr string) error {
	port := g.settings.ProtocolPort
	if port == 0 {
		port = 22
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := dialContext(ctx, "tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return conn.Close()
}

func (g *InstanceGroup) waitAddress(ctx context.Context, name string) (string, error) {
	var last error
	for {
		a, err := g.guestAddress(ctx, name)
		if errors.Is(err, ErrNotFound) {
			return "", err
		}
		if err == nil {
			return a, nil
		}
		last = err
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("no address for %s from the guest agent or a DHCP lease: %w (last: %v); check that qemu-guest-agent runs in the base image or the network is libvirt-managed, and the guest has a lease", name, ctx.Err(), last)
		case <-time.After(pollInterval):
		}
	}
}

// guestAddress asks the guest agent first and falls back to libvirt's DHCP
// leases when the agent yields no usable address. With neither it returns the
// agent's error and the lease lookup's.
func (g *InstanceGroup) guestAddress(ctx context.Context, name string) (string, error) {
	addrs, err := g.client.GuestAddresses(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return "", err
	}
	if err == nil {
		if a := pickAddress(addrs); a != "" {
			return a, nil
		}
		err = errors.New("agent reported no usable address")
	}
	leases, lerr := g.client.LeaseAddresses(ctx, name)
	if lerr == nil {
		if a := pickAddress(leases); a != "" {
			return a, nil
		}
		lerr = errors.New("no usable lease")
	}
	return "", fmt.Errorf("%w; leases: %v", err, lerr)
}

// pickAddress prefers an IPv4 address over a global IPv6 one and ignores
// loopback and link-local ones. Addresses are those of the instance's own
// interface.
func pickAddress(addrs []string) string {
	var v6 string
	for _, s := range addrs {
		a, err := netip.ParseAddr(s)
		if err != nil || !a.IsGlobalUnicast() {
			continue
		}
		if a.Is4() {
			return a.String()
		}
		if v6 == "" {
			v6 = a.String()
		}
	}
	return v6
}

func (g *InstanceGroup) Heartbeat(ctx context.Context, instance string) error {
	running, err := g.client.DomainRunning(ctx, instance)
	if err != nil {
		return fmt.Errorf("%w: %v", provider.ErrInstanceUnhealthy, err)
	}
	if !running {
		return fmt.Errorf("%w: domain %s is not running", provider.ErrInstanceUnhealthy, instance)
	}
	addr, err := g.guestAddress(ctx, instance)
	if err != nil {
		return fmt.Errorf("%w: %v", provider.ErrInstanceUnhealthy, err)
	}
	if err := g.dialSSH(ctx, addr); err != nil {
		return fmt.Errorf("%w: %v", provider.ErrInstanceUnhealthy, err)
	}
	if g.reapAfter > 0 {
		if err := g.renewLease(ctx, instance); err != nil {
			return fmt.Errorf("%w: renewing its lease: %v", provider.ErrInstanceUnhealthy, err)
		}
	}
	return nil
}

func (g *InstanceGroup) Suspend(context.Context, []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Resume(context.Context, []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Shutdown only closes the libvirt connection: deleting is Decrease's job.
func (g *InstanceGroup) Shutdown(context.Context) error {
	if g.client == nil {
		return nil
	}
	return g.client.Close()
}

// checkHardware reads the connection's domain capabilities once and checks
// each hardware key against them.
func (g *InstanceGroup) checkHardware(ctx context.Context, client Client) error {
	machine := ""
	if g.Firmware == firmwareEFI {
		machine = "q35"
	}
	caps, err := client.DomainCaps(ctx, machine)
	if err != nil {
		return fmt.Errorf("reading domain capabilities for the hardware keys: %w", err)
	}
	if g.TPM {
		ok := caps.TPM && slices.Contains(caps.TPMModels, "tpm-tis") &&
			slices.Contains(caps.TPMBackends, "emulator") && slices.Contains(caps.TPMVersions, "2.0")
		if !ok {
			return errors.New("plugin_config.tpm needs libvirt 8.6.0 or newer with swtpm installed on the host, offering model tpm-tis and an emulator backend at version 2.0; install swtpm and swtpm-tools, or unset tpm")
		}
	}
	if len(g.PCIDevices) > 0 {
		if !caps.PCIHostdev || !slices.Contains(caps.PCIBackends, "vfio") {
			return errors.New("plugin_config.pci_devices needs PCI hostdev passthrough with the vfio backend; enable the IOMMU and load vfio-pci on the host, or unset pci_devices")
		}
		return g.checkPCI(ctx, client)
	}
	return nil
}
