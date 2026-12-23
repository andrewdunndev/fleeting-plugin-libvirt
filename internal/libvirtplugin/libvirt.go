package libvirtplugin

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
)

type libvirtClient struct {
	uri    *url.URL
	dial   func(*url.URL) (*libvirt.Libvirt, error)
	live   func(*libvirt.Libvirt) bool
	hangup func(*libvirt.Libvirt) error
	log    hclog.Logger

	mu  sync.Mutex
	cur *link
	// down is set from a lost connection until a call succeeds again, so
	// that an outage logs one warning.
	down bool
}

// link is one libvirt connection and the number of operations using it.
type link struct {
	l    *libvirt.Libvirt
	busy int
}

func dialLibvirt(uri string) (Client, error) {
	u, err := url.Parse(uri)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("plugin_config.uri is not a valid URL: %w", err)
	}
	c := &libvirtClient{uri: u, dial: libvirt.ConnectToURI, live: (*libvirt.Libvirt).IsConnected, hangup: (*libvirt.Libvirt).Disconnect}
	_, done, err := c.conn(context.Background())
	if err != nil {
		return nil, err
	}
	done(&err)
	return c, nil
}

// conn hands an operation the connection for all of its calls, redialing
// when libvirtd has dropped the current one, so a daemon restart does not
// outlive the plugin. The operation passes its error to done; the dial runs
// under the lock so that concurrent operations share one redial.
func (c *libvirtClient) conn(ctx context.Context) (*libvirt.Libvirt, func(*error), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != nil && !c.live(c.cur.l) {
		c.retire(errors.New("libvirtd closed the connection"))
	}
	if c.cur == nil {
		l, err := c.dial(c.uri)
		if err != nil {
			return nil, nil, fmt.Errorf("connecting to %s: %s; check the socket path and that the user may use it", c.uri.Redacted(), scrub(err.Error(), c.uri))
		}
		c.cur = &link{l: l}
	}
	k := c.cur
	k.busy++
	return k.l, func(err *error) { c.release(k, *err) }, nil
}

// release ends an operation on k. A closed error retires k, since libvirtd
// can keep the socket open while failing every call as closed, as when it
// lost the daemon behind it. The last operation to leave a retired
// connection hangs it up, so a call still in flight on it is not cut off.
func (c *libvirtClient) release(k *link, err error) {
	c.mu.Lock()
	k.busy--
	if c.cur == k && closedErr(err) {
		c.retire(err)
	}
	if c.cur == k && err == nil {
		c.down = false
	}
	idle := c.cur != k && k.busy == 0
	c.mu.Unlock()
	if idle {
		_ = c.hangup(k.l)
	}
}

// retire drops the current connection, logging the first loss of an outage.
func (c *libvirtClient) retire(why error) {
	if !c.down && c.log != nil {
		c.log.Warn("libvirt connection lost, redialing", "err", why)
	}
	c.cur, c.down = nil, true
}

func closedErr(err error) bool {
	var e libvirt.Error
	return errors.Is(err, libvirt.ErrInterrupted) ||
		errors.As(err, &e) && strings.Contains(e.Message, "client socket is closed")
}

func (c *libvirtClient) Close() error {
	c.mu.Lock()
	k := c.cur
	c.cur = nil
	idle := k != nil && k.busy == 0
	c.mu.Unlock()
	if !idle {
		return nil
	}
	return c.hangup(k.l)
}

func hasCode(err error, codes ...libvirt.ErrorNumber) bool {
	var e libvirt.Error
	if !errors.As(err, &e) {
		return false
	}
	for _, code := range codes {
		if e.Code == uint32(code) {
			return true
		}
	}
	return false
}

func lookupPool(l *libvirt.Libvirt, name string) (libvirt.StoragePool, error) {
	p, err := l.StoragePoolLookupByName(name)
	if hasCode(err, libvirt.ErrNoStoragePool) {
		return p, fmt.Errorf("storage pool %q does not exist; check plugin_config.pool_name", name)
	}
	return p, err
}

func (c *libvirtClient) BaseVolume(ctx context.Context, pool, name string) (_ Base, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return Base{}, err
	}
	defer done(&err)
	p, err := lookupPool(l, pool)
	if err != nil {
		return Base{}, err
	}
	v, err := l.StorageVolLookupByName(p, name)
	if hasCode(err, libvirt.ErrNoStorageVol) {
		return Base{}, fmt.Errorf("volume %q in pool %q: %w", name, pool, ErrNotFound)
	}
	if err != nil {
		return Base{}, err
	}
	_, capacity, _, err := l.StorageVolGetInfo(v)
	if err != nil {
		return Base{}, err
	}
	path, err := l.StorageVolGetPath(v)
	if err != nil {
		return Base{}, err
	}
	desc, err := l.StorageVolGetXMLDesc(v, 0)
	if err != nil {
		return Base{}, err
	}
	format, err := parseVolumeFormat(desc)
	if err != nil {
		return Base{}, err
	}
	return Base{Path: path, Format: format, CapacityBytes: capacity}, nil
}

func (c *libvirtClient) CreateVolume(ctx context.Context, pool, _, xml string) (_ string, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return "", err
	}
	defer done(&err)
	p, err := lookupPool(l, pool)
	if err != nil {
		return "", err
	}
	v, err := l.StorageVolCreateXML(p, xml, 0)
	if err != nil {
		return "", err
	}
	path, err := l.StorageVolGetPath(v)
	if err != nil {
		_ = l.StorageVolDelete(v, libvirt.StorageVolDeleteNormal)
		return "", err
	}
	return path, nil
}

func (c *libvirtClient) DeleteVolume(ctx context.Context, pool, name string) (err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	p, err := lookupPool(l, pool)
	if err != nil {
		return err
	}
	v, err := l.StorageVolLookupByName(p, name)
	if hasCode(err, libvirt.ErrNoStorageVol) {
		return fmt.Errorf("volume %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return err
	}
	err = l.StorageVolDelete(v, libvirt.StorageVolDeleteNormal)
	if hasCode(err, libvirt.ErrNoStorageVol) {
		return fmt.Errorf("volume %q: %w", name, ErrNotFound)
	}
	return err
}

func (c *libvirtClient) ListVolumes(ctx context.Context, pool string) (_ []string, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer done(&err)
	p, err := lookupPool(l, pool)
	if err != nil {
		return nil, err
	}
	vols, _, err := l.StoragePoolListAllVolumes(p, 1, 0)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(vols))
	for i, v := range vols {
		names[i] = v.Name
	}
	return names, nil
}

func (c *libvirtClient) CreateDomain(ctx context.Context, xml string) (err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	_, err = l.DomainCreateXML(xml, libvirt.DomainNone)
	return err
}

func lookupDomain(l *libvirt.Libvirt, name string) (libvirt.Domain, error) {
	d, err := l.DomainLookupByName(name)
	if hasCode(err, libvirt.ErrNoDomain) {
		return d, fmt.Errorf("domain %q: %w", name, ErrNotFound)
	}
	return d, err
}

func (c *libvirtClient) DestroyDomain(ctx context.Context, name string) (err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	d, err := lookupDomain(l, name)
	if err != nil {
		return err
	}
	err = l.DomainDestroy(d)
	if hasCode(err, libvirt.ErrNoDomain, libvirt.ErrOperationInvalid) {
		return fmt.Errorf("domain %q: %w", name, ErrNotFound)
	}
	return err
}

func (c *libvirtClient) SetLease(ctx context.Context, name, xml string) (err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	d, err := lookupDomain(l, name)
	if err != nil {
		return err
	}
	var meta libvirt.OptString
	if xml != "" {
		meta = libvirt.OptString{xml}
	}
	err = l.DomainSetMetadata(d, int32(libvirt.DomainMetadataElement), meta,
		libvirt.OptString{"lease"}, libvirt.OptString{leaseNS}, libvirt.DomainAffectLive)
	if hasCode(err, libvirt.ErrNoDomain, libvirt.ErrOperationInvalid) {
		return fmt.Errorf("domain %q: %w", name, ErrNotFound)
	}
	return err
}

func (c *libvirtClient) ListDomains(ctx context.Context, namePrefix string) (_ []DomainInfo, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer done(&err)
	doms, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		return nil, err
	}
	var out []DomainInfo
	for _, d := range doms {
		if !strings.HasPrefix(d.Name, namePrefix) {
			continue
		}
		desc, err := l.DomainGetXMLDesc(d, 0)
		if hasCode(err, libvirt.ErrNoDomain) {
			continue
		}
		if err != nil {
			return nil, err
		}
		info, err := parseDomainXML(desc)
		if err != nil {
			return nil, err
		}
		info.Name = d.Name
		out = append(out, info)
	}
	return out, nil
}

func (c *libvirtClient) DomainRunning(ctx context.Context, name string) (_ bool, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return false, err
	}
	defer done(&err)
	d, err := lookupDomain(l, name)
	if err != nil {
		return false, err
	}
	state, _, err := l.DomainGetState(d, 0)
	if hasCode(err, libvirt.ErrNoDomain) {
		return false, fmt.Errorf("domain %q: %w", name, ErrNotFound)
	}
	return state == int32(libvirt.DomainRunning), err
}

func (c *libvirtClient) GuestAddresses(ctx context.Context, name string) ([]string, error) {
	return c.addresses(ctx, name, libvirt.DomainInterfaceAddressesSrcAgent)
}

func (c *libvirtClient) LeaseAddresses(ctx context.Context, name string) ([]string, error) {
	return c.addresses(ctx, name, libvirt.DomainInterfaceAddressesSrcLease)
}

func (c *libvirtClient) addresses(ctx context.Context, name string, src libvirt.DomainInterfaceAddressesSource) (_ []string, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer done(&err)
	d, err := lookupDomain(l, name)
	if err != nil {
		return nil, err
	}
	desc, err := l.DomainGetXMLDesc(d, 0)
	if hasCode(err, libvirt.ErrNoDomain) {
		return nil, fmt.Errorf("domain %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	mac, err := parseDomainMAC(desc)
	if err != nil {
		return nil, err
	}
	ifaces, err := l.DomainInterfaceAddresses(d, uint32(src), 0)
	if hasCode(err, libvirt.ErrNoDomain) {
		return nil, fmt.Errorf("domain %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return addressesOfMAC(ifaces, mac), nil
}

// addressesOfMAC returns the addresses of the guest interface whose hardware
// address is mac, so that bridges and container networks inside the guest
// never supply the connect address.
func addressesOfMAC(ifaces []libvirt.DomainInterface, mac string) []string {
	var addrs []string
	for _, i := range ifaces {
		if len(i.Hwaddr) == 0 || !strings.EqualFold(i.Hwaddr[0], mac) {
			continue
		}
		for _, a := range i.Addrs {
			addrs = append(addrs, a.Addr)
		}
	}
	return addrs
}

// scrub removes the URI password from text that may echo it.
func scrub(s string, u *url.URL) string {
	if pw, ok := u.User.Password(); ok && pw != "" {
		s = strings.ReplaceAll(s, pw, "xxxxx")
	}
	return s
}

func (c *libvirtClient) LibVersion(ctx context.Context) (_ uint64, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return 0, err
	}
	defer done(&err)
	return l.ConnectGetLibVersion()
}

func (c *libvirtClient) CloneVolume(ctx context.Context, pool, src, _, xml string) (_ string, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return "", err
	}
	defer done(&err)
	p, err := lookupPool(l, pool)
	if err != nil {
		return "", err
	}
	from, err := l.StorageVolLookupByName(p, src)
	if hasCode(err, libvirt.ErrNoStorageVol) {
		return "", fmt.Errorf("volume %q in pool %q: %w", src, pool, ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	v, err := l.StorageVolCreateXMLFrom(p, xml, from, 0)
	if err != nil {
		return "", err
	}
	path, err := l.StorageVolGetPath(v)
	if err != nil {
		_ = l.StorageVolDelete(v, libvirt.StorageVolDeleteNormal)
		return "", err
	}
	return path, nil
}

func (c *libvirtClient) DomainCaps(ctx context.Context, machine string) (_ DomainCaps, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return DomainCaps{}, err
	}
	defer done(&err)
	var m libvirt.OptString
	if machine != "" {
		m = libvirt.OptString{machine}
	}
	s, err := l.ConnectGetDomainCapabilities(nil, nil, m, libvirt.OptString{"kvm"}, 0)
	if err != nil {
		return DomainCaps{}, err
	}
	return parseDomainCaps(s)
}

func (c *libvirtClient) NodeDeviceXML(ctx context.Context, name string) (_ string, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return "", err
	}
	defer done(&err)
	return l.NodeDeviceGetXMLDesc(name, 0)
}

func (c *libvirtClient) ActiveDomainsXML(ctx context.Context) (_ []string, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer done(&err)
	doms, _, err := l.ConnectListAllDomains(1, libvirt.ConnectListDomainsActive)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range doms {
		desc, err := l.DomainGetXMLDesc(d, 0)
		if hasCode(err, libvirt.ErrNoDomain) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, desc)
	}
	return out, nil
}

// ResidentMemory leaves out a domain that is busy with another libvirt job
// rather than wait for it under the caller's lock.
func (c *libvirtClient) ResidentMemory(ctx context.Context) (_ map[string]uint64, err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer done(&err)
	stats, err := l.ConnectGetAllDomainStats(nil, uint32(libvirt.DomainStatsBalloon),
		uint32(libvirt.ConnectGetAllDomainsStatsActive|libvirt.ConnectGetAllDomainsStatsNowait))
	if err != nil {
		return nil, err
	}
	return residentOf(stats), nil
}

func residentOf(stats []libvirt.DomainStatsRecord) map[string]uint64 {
	out := map[string]uint64{}
	for _, s := range stats {
		for _, p := range s.Params {
			if kib, ok := p.Value.I.(uint64); ok && p.Field == libvirt.DomainStatsBalloonRss {
				out[s.Dom.Name] = kib
			}
		}
	}
	return out
}

func (c *libvirtClient) NWFilterExists(ctx context.Context, name string) (err error) {
	l, done, err := c.conn(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	_, err = l.NwfilterLookupByName(name)
	if hasCode(err, libvirt.ErrNoNwfilter) {
		return ErrNotFound
	}
	return err
}
