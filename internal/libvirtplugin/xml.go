package libvirtplugin

import (
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"

	"libvirt.org/go/libvirtxml"
)

type domainSpec struct {
	Name           string
	Title          string
	Prefix         string
	Partition      string
	Network        string
	NWFilter       string // empty attaches no filter
	NWFilterParams map[string]string
	DiskPath       string
	VCPU           int
	MemoryMiB      int
	CredentialKey  string // credential name; empty seeds nothing
	Firmware       string // "efi" selects libvirt firmware autoselection
	SecureBoot     bool
	NVRAMPath      string
	NVRAMFormat    string
	TPM            bool
	PCIAddress     string // lower-case PCI address of the hostdev; empty adds none
	AuthorizedKey  string
	LeaseXML       string // empty adds no lease
}

// instanceMeta is the plugin's own element in domain metadata, how a domain
// is recognised as ours.
type instanceMeta struct {
	XMLName xml.Name `xml:"urn:fleeting-plugin-libvirt:v1 instance"`
	Prefix  string   `xml:"prefix"`
}

const guestAgentChannel = "org.qemu.guest_agent.0"

func domainXML(s domainSpec) (string, error) {
	meta, err := xml.Marshal(instanceMeta{Prefix: s.Prefix})
	if err != nil {
		return "", fmt.Errorf("building domain XML: %w", err)
	}
	var port uint
	d := libvirtxml.Domain{
		Type:       "kvm",
		Name:       s.Name,
		Title:      s.Title,
		Metadata:   &libvirtxml.DomainMetadata{XML: string(meta) + s.LeaseXML},
		Memory:     &libvirtxml.DomainMemory{Unit: "MiB", Value: uint(s.MemoryMiB)},
		VCPU:       &libvirtxml.DomainVCPU{Value: uint(s.VCPU)},
		OS:         &libvirtxml.DomainOS{Type: &libvirtxml.DomainOSType{Type: "hvm"}},
		Features:   &libvirtxml.DomainFeatureList{ACPI: &libvirtxml.DomainFeature{}, APIC: &libvirtxml.DomainFeatureAPIC{}},
		CPU:        &libvirtxml.DomainCPU{Mode: "host-passthrough", Check: "none"},
		OnPoweroff: "destroy",
		OnReboot:   "restart",
		OnCrash:    "destroy",
		Clock: &libvirtxml.DomainClock{Offset: "utc", Timer: []libvirtxml.DomainTimer{
			{Name: "rtc", TickPolicy: "catchup"},
			{Name: "pit", TickPolicy: "delay"},
			{Name: "hpet", Present: "no"},
		}},
	}
	if s.Firmware == firmwareEFI {
		d.OS.Firmware = firmwareEFI
		d.OS.Type.Machine = "q35"
		d.OS.Loader = &libvirtxml.DomainLoader{Format: "qcow2"}
		d.OS.FirmwareInfo = &libvirtxml.DomainOSFirmwareInfo{Features: []libvirtxml.DomainOSFirmwareFeature{
			{Enabled: "no", Name: "secure-boot"},
		}}
		d.OS.NVRam = &libvirtxml.DomainNVRam{Format: s.NVRAMFormat, NVRam: s.NVRAMPath}
		if s.SecureBoot {
			d.OS.FirmwareInfo.Features = []libvirtxml.DomainOSFirmwareFeature{
				{Enabled: "yes", Name: "secure-boot"},
				{Enabled: "no", Name: "enrolled-keys"},
			}
			d.Features.SMM = &libvirtxml.DomainFeatureSMM{State: "on"}
		}
	}
	if s.Partition != "" {
		d.Resource = &libvirtxml.DomainResource{Partition: s.Partition}
	}
	if s.CredentialKey != "" {
		d.OS.SMBios = &libvirtxml.DomainSMBios{Mode: "sysinfo"}
		d.SysInfo = []libvirtxml.DomainSysInfo{{SMBIOS: &libvirtxml.DomainSysInfoSMBIOS{
			OEMStrings: &libvirtxml.DomainSysInfoOEMStrings{Entry: []string{
				"io.systemd.credential:" + s.CredentialKey + "=" + s.AuthorizedKey,
			}},
		}}}
	}

	iface := libvirtxml.DomainInterface{
		Source: &libvirtxml.DomainInterfaceSource{Network: &libvirtxml.DomainInterfaceSourceNetwork{Network: s.Network}},
		Model:  &libvirtxml.DomainInterfaceModel{Type: "virtio"},
	}
	if s.NWFilter != "" {
		ref := &libvirtxml.DomainInterfaceFilterRef{Filter: s.NWFilter}
		for _, k := range slices.Sorted(maps.Keys(s.NWFilterParams)) {
			ref.Parameters = append(ref.Parameters, libvirtxml.DomainInterfaceFilterParam{Name: k, Value: s.NWFilterParams[k]})
		}
		iface.FilterRef = ref
	}
	d.Devices = &libvirtxml.DomainDeviceList{
		Disks: []libvirtxml.DomainDisk{{
			Device: "disk",
			Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "qcow2"},
			Source: &libvirtxml.DomainDiskSource{File: &libvirtxml.DomainDiskSourceFile{File: s.DiskPath}},
			Target: &libvirtxml.DomainDiskTarget{Dev: "vda", Bus: "virtio"},
		}},
		Interfaces: []libvirtxml.DomainInterface{iface},
		Channels: []libvirtxml.DomainChannel{{
			Source: &libvirtxml.DomainChardevSource{UNIX: &libvirtxml.DomainChardevSourceUNIX{}},
			Target: &libvirtxml.DomainChannelTarget{VirtIO: &libvirtxml.DomainChannelTargetVirtIO{Name: guestAgentChannel}},
		}},
		Serials: []libvirtxml.DomainSerial{{
			Source: &libvirtxml.DomainChardevSource{Pty: &libvirtxml.DomainChardevSourcePty{}},
			Target: &libvirtxml.DomainSerialTarget{Port: &port},
		}},
		Consoles: []libvirtxml.DomainConsole{{
			Source: &libvirtxml.DomainChardevSource{Pty: &libvirtxml.DomainChardevSourcePty{}},
			Target: &libvirtxml.DomainConsoleTarget{Type: "serial", Port: &port},
		}},
		RNGs: []libvirtxml.DomainRNG{{
			Model:   "virtio",
			Backend: &libvirtxml.DomainRNGBackend{Random: &libvirtxml.DomainRNGBackendRandom{Device: "/dev/urandom"}},
		}},
	}
	if s.TPM {
		d.Devices.TPMs = []libvirtxml.DomainTPM{{
			Model:   "tpm-tis",
			Backend: &libvirtxml.DomainTPMBackend{Emulator: &libvirtxml.DomainTPMBackendEmulator{Version: "2.0"}},
		}}
	}
	if s.PCIAddress != "" {
		a, err := parsePCIAddress(s.PCIAddress)
		if err != nil {
			return "", fmt.Errorf("building domain XML: %w", err)
		}
		d.Devices.Hostdevs = []libvirtxml.DomainHostdev{{
			Managed: "no",
			SubsysPCI: &libvirtxml.DomainHostdevSubsysPCI{
				Source: &libvirtxml.DomainHostdevSubsysPCISource{Address: &a},
			},
		}}
	}

	out, err := d.Marshal()
	if err != nil {
		return "", fmt.Errorf("building domain XML: %w", err)
	}
	return out, nil
}

// parsePCIAddress reads the lower-case 0000:03:00.0 form.
func parsePCIAddress(s string) (libvirtxml.DomainAddressPCI, error) {
	var d, b, sl, f uint
	if n, err := fmt.Sscanf(s, "%x:%x:%x.%x", &d, &b, &sl, &f); err != nil || n != 4 {
		return libvirtxml.DomainAddressPCI{}, fmt.Errorf("PCI address %q is not of the form 0000:03:00.0", s)
	}
	return libvirtxml.DomainAddressPCI{Domain: &d, Bus: &b, Slot: &sl, Function: &f}, nil
}

// volumeXML describes a qcow2 overlay on base. The base format defaults to
// qcow2 when the pool does not report one.
func volumeXML(name string, base Base, capacity uint64) (string, error) {
	backing := base.Format
	if backing == "" {
		backing = "qcow2"
	}
	v := libvirtxml.StorageVolume{
		Name:         name,
		Capacity:     &libvirtxml.StorageVolumeSize{Unit: "bytes", Value: capacity},
		Target:       &libvirtxml.StorageVolumeTarget{Format: &libvirtxml.StorageVolumeTargetFormat{Type: "qcow2"}},
		BackingStore: &libvirtxml.StorageVolumeBackingStore{Path: base.Path, Format: &libvirtxml.StorageVolumeTargetFormat{Type: backing}},
	}
	out, err := v.Marshal()
	if err != nil {
		return "", fmt.Errorf("building volume XML: %w", err)
	}
	return out, nil
}

// nvramXML describes a copy of the NVRAM template in its own format.
func nvramXML(name, format string, capacity uint64) (string, error) {
	v := libvirtxml.StorageVolume{
		Name:     name,
		Capacity: &libvirtxml.StorageVolumeSize{Unit: "bytes", Value: capacity},
		Target:   &libvirtxml.StorageVolumeTarget{Format: &libvirtxml.StorageVolumeTargetFormat{Type: format}},
	}
	out, err := v.Marshal()
	if err != nil {
		return "", fmt.Errorf("building NVRAM volume XML: %w", err)
	}
	return out, nil
}

// parseDomainXML extracts the identity of a domain from libvirt's XML.
func parseDomainXML(s string) (DomainInfo, error) {
	var d libvirtxml.Domain
	if err := d.Unmarshal(s); err != nil {
		return DomainInfo{}, fmt.Errorf("parsing domain XML: %w", err)
	}
	info := DomainInfo{Name: d.Name}
	if d.Metadata != nil {
		// Metadata is opaque inner XML shared with other tools; wrapping it
		// restores the root the namespace lookup needs.
		var m struct {
			Instance instanceMeta `xml:"urn:fleeting-plugin-libvirt:v1 instance"`
		}
		doc := []byte("<metadata>" + d.Metadata.XML + "</metadata>")
		if err := xml.Unmarshal(doc, &m); err != nil {
			return DomainInfo{}, fmt.Errorf("parsing the metadata of domain %s: %w", d.Name, err)
		}
		info.Prefix = m.Instance.Prefix
		info.Lease, info.LeaseErr = parseLease(doc)
	}
	return info, nil
}

// parseDomainMAC returns the hardware address of the domain's interface.
func parseDomainMAC(s string) (string, error) {
	var d libvirtxml.Domain
	if err := d.Unmarshal(s); err != nil {
		return "", fmt.Errorf("parsing domain XML: %w", err)
	}
	if d.Devices == nil || len(d.Devices.Interfaces) == 0 || d.Devices.Interfaces[0].MAC == nil {
		return "", nil
	}
	return d.Devices.Interfaces[0].MAC.Address, nil
}

// domainMemory is what the memory check needs to know about a domain.
type domainMemory struct {
	Name      string
	Partition string
	MemoryMiB int
}

func parseDomainMemory(s string) (domainMemory, error) {
	var d libvirtxml.Domain
	if err := d.Unmarshal(s); err != nil {
		return domainMemory{}, fmt.Errorf("parsing domain XML: %w", err)
	}
	// libvirt reports memory in KiB whatever unit the domain was defined with.
	// An empty element reads as zero.
	if d.Memory == nil || d.Memory.Unit != "KiB" || d.Memory.Value == 0 {
		return domainMemory{}, fmt.Errorf("domain %q reports no memory size in KiB", d.Name)
	}
	out := domainMemory{Name: d.Name, Partition: defaultPartition, MemoryMiB: int((d.Memory.Value-1)>>10) + 1}
	if d.Resource != nil && d.Resource.Partition != "" {
		out.Partition = d.Resource.Partition
	}
	return out, nil
}

// parseVolumeFormat returns target/format@type of a volume's XML.
func parseVolumeFormat(s string) (string, error) {
	var v libvirtxml.StorageVolume
	if err := v.Unmarshal(s); err != nil {
		return "", fmt.Errorf("parsing volume XML: %w", err)
	}
	if v.Target == nil || v.Target.Format == nil {
		return "", nil
	}
	return v.Target.Format.Type, nil
}

// parseDomainCaps reads the TPM and PCI hostdev enumerations from libvirt's
// domain capabilities.
func parseDomainCaps(s string) (DomainCaps, error) {
	var c libvirtxml.DomainCaps
	if err := c.Unmarshal(s); err != nil {
		return DomainCaps{}, fmt.Errorf("parsing domain capabilities: %w", err)
	}
	var tpm, hostdev libvirtxml.DomainCapsDevice
	if c.Devices != nil {
		if c.Devices.TPM != nil {
			tpm = *c.Devices.TPM
		}
		if c.Devices.HostDev != nil {
			hostdev = *c.Devices.HostDev
		}
	}
	vals := func(f libvirtxml.DomainCapsDevice, name string) []string {
		for _, e := range f.Enums {
			if e.Name == name {
				return e.Values
			}
		}
		return nil
	}
	return DomainCaps{
		TPM:         tpm.Supported == "yes",
		TPMModels:   vals(tpm, "model"),
		TPMBackends: vals(tpm, "backendModel"),
		TPMVersions: vals(tpm, "backendVersion"),
		PCIHostdev:  hostdev.Supported == "yes" && slices.Contains(vals(hostdev, "subsysType"), "pci"),
		PCIBackends: vals(hostdev, "pciBackend"),
	}, nil
}

// nodeDevice is the part of a PCI node-device description the pool checks use.
type nodeDevice struct {
	Driver string
	Class  string
	// Group is the IOMMU group number, -1 when the device has none.
	Group int
	// Peers are the group's members, this device included, as lower-case
	// PCI addresses.
	Peers []string
}

func parseNodeDevice(s string) (nodeDevice, error) {
	var d libvirtxml.NodeDevice
	if err := d.Unmarshal(s); err != nil {
		return nodeDevice{}, fmt.Errorf("parsing node device: %w", err)
	}
	pci := d.Capability.PCI
	if pci == nil {
		return nodeDevice{}, fmt.Errorf("node device is not a PCI device")
	}
	out := nodeDevice{Class: strings.ToLower(strings.TrimSpace(pci.Class)), Group: -1}
	if d.Driver != nil {
		out.Driver = d.Driver.Name
	}
	if g := pci.IOMMUGroup; g != nil {
		out.Group = g.Number
		for _, a := range g.Address {
			out.Peers = append(out.Peers, pciAddress(a.Domain, a.Bus, a.Slot, a.Function))
		}
	}
	return out, nil
}

// pciAddress renders libvirt's address fields in the lower-case 0000:03:00.0
// form.
func pciAddress(domain, bus, slot, function *uint) string {
	v := func(p *uint) uint {
		if p == nil {
			return 0
		}
		return *p
	}
	return fmt.Sprintf("%04x:%02x:%02x.%x", v(domain), v(bus), v(slot), v(function))
}

// parseHostdevAddresses returns the host PCI addresses a domain passes
// through, as a hostdev, an interface or an NVMe disk. The guest-side address
// child and hostdevs of other kinds are not host addresses and are ignored.
func parseHostdevAddresses(s string) ([]string, error) {
	var d libvirtxml.Domain
	if err := d.Unmarshal(s); err != nil {
		return nil, fmt.Errorf("parsing domain XML: %w", err)
	}
	if d.Devices == nil {
		return nil, nil
	}
	var out []string
	add := func(a *libvirtxml.DomainAddressPCI) {
		if a != nil && a.Bus != nil {
			out = append(out, pciAddress(a.Domain, a.Bus, a.Slot, a.Function))
		}
	}
	for _, h := range d.Devices.Hostdevs {
		if h.SubsysPCI != nil && h.SubsysPCI.Source != nil {
			add(h.SubsysPCI.Source.Address)
		}
	}
	for _, i := range d.Devices.Interfaces {
		if i.Source != nil && i.Source.Hostdev != nil && i.Source.Hostdev.PCI != nil {
			add(i.Source.Hostdev.PCI.Address)
		}
	}
	for _, k := range d.Devices.Disks {
		if k.Source != nil && k.Source.NVME != nil && k.Source.NVME.PCI != nil {
			add(k.Source.NVME.PCI.Address)
		}
	}
	return out, nil
}
