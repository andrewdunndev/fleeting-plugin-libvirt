package libvirtplugin

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	pciAddressPattern = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	pciBridgeClass    = regexp.MustCompile(`^0x06[0-9a-f]{4}$`)
)

const driverVFIO = "vfio-pci"

// pciNodeName is libvirt's node-device name for a PCI address.
func pciNodeName(addr string) string {
	return "pci_" + strings.NewReplacer(":", "_", ".", "_").Replace(addr)
}

// normalizePCI lower-cases the pool and checks its shape and uniqueness.
func (c *Config) normalizePCI() error {
	if len(c.PCIDevices) == 0 {
		return nil
	}
	if u, err := url.Parse(c.URI); err == nil && strings.HasSuffix(u.Path, "/session") {
		return fmt.Errorf("plugin_config.pci_devices is not supported with the session URI %q: use the system daemon, qemu:///system", c.URI)
	}
	seen := map[string]bool{}
	for i, a := range c.PCIDevices {
		a = strings.ToLower(a)
		if !pciAddressPattern.MatchString(a) {
			return fmt.Errorf("plugin_config.pci_devices entry %q must be a PCI address such as 0000:03:00.0", c.PCIDevices[i])
		}
		if seen[a] {
			return fmt.Errorf("plugin_config.pci_devices lists %s twice", a)
		}
		seen[a] = true
		c.PCIDevices[i] = a
	}
	return nil
}

// checkPCI reads each pool device and its IOMMU group peers and refuses a
// pool the host has not prepared for passthrough.
func (g *InstanceGroup) checkPCI(ctx context.Context, client Client) error {
	pool := map[string]bool{}
	for _, a := range g.PCIDevices {
		pool[a] = true
	}
	groups := map[int]string{}
	g.groupPeers = map[string][]string{}
	for _, a := range g.PCIDevices {
		d, err := readPoolDevice(ctx, client, a)
		if err != nil {
			return err
		}
		if other, ok := groups[d.Group]; ok {
			return fmt.Errorf("plugin_config.pci_devices %s and %s share IOMMU group %d; list one of them", other, a, d.Group)
		}
		groups[d.Group] = a
		g.groupPeers[a] = d.Peers
		for _, p := range d.Peers {
			if p != a && pool[p] {
				return fmt.Errorf("plugin_config.pci_devices %s and %s share IOMMU group %d; list one of them", a, p, d.Group)
			}
		}
		if err := checkPeers(ctx, client, a, d); err != nil {
			return err
		}
	}
	return nil
}

// checkDevice reports why a pool device cannot be passed through now. The host
// can take a device back at any time after the start.
func checkDevice(ctx context.Context, client Client, addr string) error {
	d, err := readPoolDevice(ctx, client, addr)
	if err != nil {
		return err
	}
	return checkPeers(ctx, client, addr, d)
}

func readPoolDevice(ctx context.Context, client Client, addr string) (nodeDevice, error) {
	d, err := readNodeDevice(ctx, client, addr)
	if err != nil {
		return d, fmt.Errorf("plugin_config.pci_devices %s: %w; check the address, that the device is present, and that libvirt's node-device driver is installed (libvirt-daemon-driver-nodedev where libvirt comes in parts)", addr, err)
	}
	if d.Driver != driverVFIO {
		return d, fmt.Errorf("plugin_config.pci_devices %s is bound to %q, not %s; bind it to %s on the host", addr, d.Driver, driverVFIO, driverVFIO)
	}
	if d.Group < 0 {
		return d, fmt.Errorf("plugin_config.pci_devices %s is in no IOMMU group; enable the IOMMU on the host", addr)
	}
	return d, nil
}

func checkPeers(ctx context.Context, client Client, addr string, d nodeDevice) error {
	for _, p := range d.Peers {
		if p == addr {
			continue
		}
		pd, err := readNodeDevice(ctx, client, p)
		if err != nil {
			return fmt.Errorf("plugin_config.pci_devices %s: IOMMU group peer %s: %w", addr, p, err)
		}
		if !pciBridgeClass.MatchString(pd.Class) && pd.Driver != driverVFIO {
			return fmt.Errorf("plugin_config.pci_devices %s: IOMMU group peer %s is bound to %q, not %s; bind it to %s on the host", addr, p, pd.Driver, driverVFIO, driverVFIO)
		}
	}
	return nil
}

func readNodeDevice(ctx context.Context, client Client, addr string) (nodeDevice, error) {
	s, err := client.NodeDeviceXML(ctx, pciNodeName(addr))
	if err != nil {
		return nodeDevice{}, fmt.Errorf("reading node device %s: %w", pciNodeName(addr), err)
	}
	return parseNodeDevice(s)
}

// maxSize is the pool size, lowered by max_size when that is smaller; with no
// pool it is max_size alone.
func (g *InstanceGroup) maxSize() int {
	if len(g.PCIDevices) == 0 {
		return cmp.Or(g.MaxSize, unboundedSize)
	}
	if g.MaxSize > 0 {
		return min(g.MaxSize, len(g.PCIDevices))
	}
	return len(g.PCIDevices)
}
