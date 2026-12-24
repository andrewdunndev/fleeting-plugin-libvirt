package libvirtplugin

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const (
	minReapAfter = 5 * time.Minute
	// renewAfter is the age at which Update renews a lease.
	renewAfter = time.Minute
	leaseNS    = "urn:fleeting-plugin-libvirt:lease:v1"
)

var procPath = "/proc"

// daemon identifies the process that started the plugin. The start time, in
// clock ticks since boot, tells it from a later process with the same pid.
type daemon struct {
	PID   int    `xml:"pid"`
	Start uint64 `xml:"start"`
	PIDNS string `xml:"pidns"`
}

// vmLease is the plugin's second element in domain metadata, what the reaper
// judges a VM by. It has its own namespace because libvirt replaces metadata
// one namespace at a time.
type vmLease struct {
	XMLName xml.Name `xml:"urn:fleeting-plugin-libvirt:lease:v1 lease"`
	Daemon  daemon   `xml:"daemon"`
	Pool    string   `xml:"pool"`
	// Expires is in seconds since boot, which a clock step cannot move.
	Expires int64 `xml:"expires"`
}

// parseLease reads the lease from a domain's wrapped metadata, nil if it holds
// none. A lease that lacks a value is an error: read as zero, it would pass for
// one that ran out long ago under a daemon that is gone.
func parseLease(metadata []byte) (*vmLease, error) {
	var m struct {
		Lease *vmLease `xml:"urn:fleeting-plugin-libvirt:lease:v1 lease"`
	}
	if err := xml.Unmarshal(metadata, &m); err != nil {
		return nil, fmt.Errorf("unreadable lease: %w", err)
	}
	l := m.Lease
	if l != nil && (l.Daemon.PID <= 0 || l.Daemon.Start == 0 || l.Daemon.PIDNS == "" || l.Pool == "" || l.Expires == 0) {
		return nil, errors.New("unreadable lease: pid, start, pidns, pool or expires is missing")
	}
	return l, nil
}

// normalizeLease reads reap_after.
func (c *Config) normalizeLease() error {
	if c.ReapAfter == "" {
		return nil
	}
	d, err := time.ParseDuration(c.ReapAfter)
	if err != nil {
		return fmt.Errorf("plugin_config.reap_after: %w; use a duration such as \"2h30m\"", err)
	}
	if d < minReapAfter {
		return fmt.Errorf("plugin_config.reap_after %q must be at least 5m; leave it unset for no lease", c.ReapAfter)
	}
	c.reapAfter = d
	return nil
}

// findDaemon identifies a running process as the daemon.
func findDaemon(pid int) (daemon, error) {
	ns, err := pidNamespace()
	if err != nil {
		return daemon{}, err
	}
	_, start, err := processStat(pid)
	return daemon{PID: pid, Start: start, PIDNS: ns}, err
}

// gone reports whether the daemon has exited. An error means that this process
// cannot tell.
func (d daemon) gone() (bool, error) {
	ns, err := pidNamespace()
	if err != nil {
		return false, err
	}
	if ns != d.PIDNS {
		return false, fmt.Errorf("daemon pid %d is in another PID namespace", d.PID)
	}
	state, start, err := processStat(d.PID)
	if err != nil {
		// A process hidden by hidepid reads as missing too, so ask the kernel.
		if errors.Is(syscall.Kill(d.PID, 0), syscall.ESRCH) {
			return true, nil
		}
		return false, fmt.Errorf("daemon pid %d exists but cannot be read: %w", d.PID, err)
	}
	return state == "Z" || state == "X" || start != d.Start, nil
}

func pidNamespace() (string, error) {
	return os.Readlink(filepath.Join(procPath, "self/ns/pid"))
}

// processStat returns the state and start time of a process.
func processStat(pid int) (state string, start uint64, err error) {
	path := filepath.Join(procPath, strconv.Itoa(pid), "stat")
	b, err := os.ReadFile(path)
	if err != nil {
		return "", 0, err
	}
	// The command name before the last parenthesis may itself hold spaces and
	// parentheses. A field after the start time shows that it is whole.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return "", 0, fmt.Errorf("%s has no command name", path)
	}
	fields := strings.Fields(string(b[i+1:]))
	if len(fields) < 21 {
		return "", 0, fmt.Errorf("%s has %d fields after the command name, want at least 21", path, len(fields))
	}
	start, err = strconv.ParseUint(fields[19], 10, 64)
	return fields[0], start, err
}

// uptime returns the whole seconds since boot.
func uptime() (int64, error) {
	path := filepath.Join(procPath, "uptime")
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var s int64
	if _, err := fmt.Sscanf(string(b), "%d", &s); err != nil {
		return 0, fmt.Errorf("reading %s: %w", path, err)
	}
	return s, nil
}

// leaseXML returns a full lease from now on, or nothing without reap_after.
func (g *InstanceGroup) leaseXML() (string, error) {
	if g.reapAfter == 0 {
		return "", nil
	}
	now, err := uptime()
	if err != nil {
		return "", err
	}
	out, err := xml.Marshal(vmLease{Daemon: g.daemon, Pool: g.PoolName, Expires: now + int64(g.reapAfter.Seconds())})
	return string(out), err
}

// renewLease gives an instance a full lease. Without reap_after it removes the
// lease an earlier configuration left, which nothing would renew.
func (g *InstanceGroup) renewLease(ctx context.Context, name string) error {
	lease, err := g.leaseXML()
	if err != nil {
		return err
	}
	return g.client.SetLease(ctx, name, lease)
}

// keepLease renews the lease of an instance or claims it from an earlier
// daemon, and returns the state to report, empty for an instance to leave out.
// An expired lease is never claimed, since the reaper may be acting on it, nor
// is an unreadable one, which may be another daemon's.
func (g *InstanceGroup) keepLease(ctx context.Context, d DomainInfo) (provider.State, error) {
	if d.LeaseErr != nil {
		g.log.Warn("leaving out an instance; destroy its domain if no job uses it", "name", d.Name, "err", d.LeaseErr)
		return "", nil
	}
	if d.Lease == nil && g.reapAfter == 0 {
		return provider.StateRunning, nil
	}
	ours := g.reapAfter > 0 && d.Lease != nil && d.Lease.Daemon == g.daemon
	if d.Lease != nil {
		now, err := uptime()
		if err != nil {
			return "", fmt.Errorf("checking the lease of %s: %w", d.Name, err)
		}
		if ours && d.Lease.Expires-now > int64((g.reapAfter-renewAfter).Seconds()) {
			return provider.StateRunning, nil
		}
		if !ours && d.Lease.Expires <= now {
			return g.dropExpired(ctx, d), nil
		}
	}
	err := g.renewLease(ctx, d.Name)
	switch {
	case errors.Is(err, ErrNotFound):
		return "", nil
	case err != nil && ours:
		g.log.Warn("renewing lease", "name", d.Name, "err", err)
	case err != nil:
		return "", fmt.Errorf("claiming the lease of %s: %w", d.Name, err)
	}
	return provider.StateRunning, nil
}

// dropExpired removes an instance whose lease ran out under an earlier daemon
// that is gone, and leaves out one whose daemon may still run.
func (g *InstanceGroup) dropExpired(ctx context.Context, d DomainInfo) provider.State {
	gone, err := d.Lease.Daemon.gone()
	if err == nil && !gone {
		err = fmt.Errorf("daemon pid %d is still running", d.Lease.Daemon.PID)
	}
	if err == nil {
		_, err = g.Decrease(ctx, []string{d.Name})
	}
	if err != nil {
		g.log.Warn("leaving out an instance whose lease ran out under another daemon; destroy its domain if no job uses it", "name", d.Name, "err", err)
		return ""
	}
	g.log.Info("removed an instance whose lease ran out", "name", d.Name)
	return provider.StateDeleted
}
