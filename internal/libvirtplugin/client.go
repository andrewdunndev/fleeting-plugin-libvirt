package libvirtplugin

import (
	"context"
	"errors"
)

// ErrNotFound is returned by a Client when a domain or volume does not exist.
var ErrNotFound = errors.New("not found")

// Base describes the volume that instances are cloned from.
type Base struct {
	Path          string
	Format        string
	CapacityBytes uint64
}

// DomainInfo is what Update needs to know about a domain.
type DomainInfo struct {
	Name string
	// Prefix comes from the plugin's metadata namespace and is
	// empty for domains that do not carry it.
	Prefix string
	// Lease is nil for a domain without one, and for one whose lease cannot
	// be read, which LeaseErr then explains.
	Lease    *vmLease
	LeaseErr error
}

// DomainCaps is the part of libvirt's domain capabilities the plugin checks.
type DomainCaps struct {
	TPM         bool
	TPMModels   []string
	TPMBackends []string
	TPMVersions []string
	PCIHostdev  bool
	PCIBackends []string
}

// Client is the slice of libvirt the plugin uses.
type Client interface {
	Close() error
	// LibVersion returns the libvirt version as major*1000000 + minor*1000 + release.
	LibVersion(ctx context.Context) (uint64, error)
	BaseVolume(ctx context.Context, pool, name string) (Base, error)
	// CreateVolume defines a volume from XML and returns its path.
	CreateVolume(ctx context.Context, pool, name, xml string) (path string, err error)
	// CloneVolume defines a volume from XML as a copy of the volume src and
	// returns its path.
	CloneVolume(ctx context.Context, pool, src, name, xml string) (path string, err error)
	DeleteVolume(ctx context.Context, pool, name string) error
	ListVolumes(ctx context.Context, pool string) ([]string, error)
	// CreateDomain defines and starts a transient domain.
	CreateDomain(ctx context.Context, xml string) error
	DestroyDomain(ctx context.Context, name string) error
	// SetLease replaces the lease element in a running domain's metadata; an
	// empty xml removes it.
	SetLease(ctx context.Context, name, xml string) error
	// ListDomains returns the domains whose name starts with namePrefix.
	ListDomains(ctx context.Context, namePrefix string) ([]DomainInfo, error)
	DomainRunning(ctx context.Context, name string) (bool, error)
	// GuestAddresses returns the addresses the guest agent reports on the
	// interface carrying the domain's own MAC. An agent that is not up yet is
	// an error, not an empty list.
	GuestAddresses(ctx context.Context, name string) ([]string, error)
	// LeaseAddresses returns the addresses libvirt's DHCP leases hold for the
	// domain's own MAC, for guests without an agent on a libvirt-managed
	// network.
	LeaseAddresses(ctx context.Context, name string) ([]string, error)
	// ActiveDomainsXML returns the XML of every active domain on the
	// connection, whoever owns it.
	ActiveDomainsXML(ctx context.Context) ([]string, error)
	// ResidentMemory returns the resident size in KiB of each active domain by
	// name. A domain whose size libvirt cannot tell is absent.
	ResidentMemory(ctx context.Context) (map[string]uint64, error)
	// DomainCaps returns the connection's domain capabilities for virt type kvm
	// and the given machine type, empty for libvirt's default.
	DomainCaps(ctx context.Context, machine string) (DomainCaps, error)
	// NodeDeviceXML returns the description of a libvirt node device by name,
	// such as pci_0000_03_00_0.
	NodeDeviceXML(ctx context.Context, name string) (string, error)
	// NWFilterExists returns ErrNotFound when no nwfilter has the name.
	NWFilterExists(ctx context.Context, name string) error
}
