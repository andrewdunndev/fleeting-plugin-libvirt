package libvirtplugin

import (
	"encoding/xml"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The golden fixtures in testdata/golden hold the XML the plugin sent to
// libvirt before the move to libvirtxml: the reference for what a change to
// the builders may not alter. Output is compared by meaning, not bytes: same
// elements, attributes and text, with attributes and sibling element kinds
// unordered, whitespace between elements ignored and 0x-prefixed numbers
// compared by value.
//
// Regenerate the fixtures only for a deliberate change to what the plugin
// sends, and read the diff of every fixture:
//
//	go test ./internal/libvirtplugin -run TestGolden -update
var updateGolden = flag.Bool("update", false, "rewrite testdata/golden from the current builders")

type goldenCase struct {
	name string
	xml  func() (string, error)
}

func domainCase(name string, mod func(*domainSpec)) goldenCase {
	return goldenCase{"domain-" + name, func() (string, error) {
		s := fullSpec()
		if mod != nil {
			mod(&s)
		}
		return domainXML(s)
	}}
}

func goldenCases() []goldenCase {
	efi := func(s *domainSpec) {
		s.Firmware, s.NVRAMPath, s.NVRAMFormat = "efi", "/p/d.nvram", "qcow2"
	}
	return []goldenCase{
		domainCase("bios-full", nil),
		domainCase("bios-explicit", func(s *domainSpec) { s.Firmware = "bios" }),
		domainCase("bios-minimal", func(s *domainSpec) {
			s.Partition, s.CredentialKey, s.AuthorizedKey, s.Title = "", "", "", ""
		}),
		domainCase("partition-only", func(s *domainSpec) { s.CredentialKey, s.AuthorizedKey = "", "" }),
		domainCase("oem-only", func(s *domainSpec) { s.Partition = "" }),
		domainCase("oem-escaped", func(s *domainSpec) {
			s.Title = `a<b>&"c"`
			s.AuthorizedKey = `ssh-ed25519 AAAA "x" <&> comment`
		}),
		domainCase("sizes", func(s *domainSpec) {
			s.VCPU, s.MemoryMiB, s.DiskPath, s.Network = 16, 65536, "/var/lib/libvirt/images/vm 1.qcow2", "ci-net"
		}),
		domainCase("small", func(s *domainSpec) { s.VCPU, s.MemoryMiB = 1, 512 }),
		domainCase("uefi", efi),
		domainCase("uefi-nvram-raw", func(s *domainSpec) { efi(s); s.NVRAMFormat = "raw" }),
		domainCase("uefi-no-oem", func(s *domainSpec) { efi(s); s.CredentialKey, s.AuthorizedKey = "", "" }),
		domainCase("secure-boot", func(s *domainSpec) { efi(s); s.SecureBoot = true }),
		domainCase("tpm", func(s *domainSpec) { s.TPM = true }),
		domainCase("pci", func(s *domainSpec) { s.PCIAddress = "0000:03:00.0" }),
		domainCase("pci-high", func(s *domainSpec) { s.PCIAddress = "0001:af:1f.7" }),
		domainCase("nwfilter", func(s *domainSpec) { s.NWFilter = "clean-traffic" }),
		domainCase("nwfilter-params", func(s *domainSpec) {
			s.NWFilter = "clean-traffic"
			s.NWFilterParams = map[string]string{"DHCPSERVER": "192.0.2.1", "CTRL_IP_LEARNING": "dhcp", "IP": "198.51.100.7"}
		}),
		domainCase("everything", func(s *domainSpec) {
			efi(s)
			s.SecureBoot, s.TPM, s.PCIAddress = true, true, "0000:81:00.1"
			s.NWFilter = "clean-traffic"
			s.NWFilterParams = map[string]string{"DHCPSERVER": "192.0.2.1"}
		}),
		{"volume-raw-base", func() (string, error) {
			return volumeXML("job-a-1", Base{Path: "/p/b", Format: "raw"}, 1<<30)
		}},
		{"volume-default-format", func() (string, error) { return volumeXML("x", Base{Path: "/p/b"}, 1) }},
		{"volume-large", func() (string, error) {
			return volumeXML("job-b-2", Base{Path: "/var/lib/libvirt/images/base image.qcow2", Format: "qcow2"}, 1<<40)
		}},
		{"nvram-raw", func() (string, error) { return nvramXML("job-a-1.nvram", "raw", 540672) }},
		{"nvram-qcow2", func() (string, error) { return nvramXML("job-a-1.nvram", "qcow2", 262144) }},
	}
}

func TestGolden(t *testing.T) {
	for _, tc := range goldenCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.xml()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "golden", tc.name+".xml")
			if *updateGolden {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(got+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			if g, w := canonicalXML(t, got), canonicalXML(t, string(want)); g != w {
				t.Fatalf("XML differs in meaning from %s:\n got %s\nwant %s", path, g, w)
			}
		})
	}
}

type canonNode struct {
	name     string
	attrs    []string
	text     string
	children []*canonNode
}

func (n *canonNode) String() string {
	var b strings.Builder
	b.WriteString("<" + n.name)
	for _, a := range n.attrs {
		b.WriteString(" " + a)
	}
	b.WriteString(">" + n.text)
	for _, c := range n.children {
		b.WriteString(c.String())
	}
	b.WriteString("</" + n.name + ">")
	return b.String()
}

// canonicalXML renders doc in a form where documents of the same meaning are
// equal strings.
func canonicalXML(t *testing.T, doc string) string {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(doc))
	root := &canonNode{}
	stack := []*canonNode{root}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("parsing %s: %v", doc, err)
		}
		top := stack[len(stack)-1]
		switch tk := tok.(type) {
		case xml.StartElement:
			n := &canonNode{name: tk.Name.Space + " " + tk.Name.Local}
			for _, a := range tk.Attr {
				v := a.Value
				if h, ok := strings.CutPrefix(strings.ToLower(v), "0x"); ok {
					if i, err := strconv.ParseUint(h, 16, 64); err == nil {
						v = strconv.FormatUint(i, 10)
					}
				}
				n.attrs = append(n.attrs, a.Name.Space+" "+a.Name.Local+"="+strconv.Quote(v))
			}
			sort.Strings(n.attrs)
			top.children = append(top.children, n)
			stack = append(stack, n)
		case xml.EndElement:
			c := stack[len(stack)-1]
			sort.SliceStable(c.children, func(i, j int) bool { return c.children[i].name < c.children[j].name })
			stack = stack[:len(stack)-1]
		case xml.CharData:
			top.text += string(tk)
		}
	}
	var fix func(*canonNode)
	fix = func(n *canonNode) {
		if len(n.children) > 0 {
			n.text = strings.TrimSpace(n.text)
		}
		for _, c := range n.children {
			fix(c)
		}
	}
	fix(root)
	if len(root.children) != 1 {
		t.Fatalf("want one root element in %s", doc)
	}
	return root.children[0].String()
}

// libvirt's own rendering of a domain: the quoting, ordering and extra
// elements the parsers meet in production.
const realDomainXML = `<domain type='kvm' id='7'>
  <name>job-a-1</name>
  <uuid>4f1b4c3e-6b0e-4e5b-9f3a-1d2c3b4a5f60</uuid>
  <title>runner</title>
  <metadata>
    <instance xmlns="urn:fleeting-plugin-libvirt:v1">
      <prefix>job-</prefix>
    </instance>
  </metadata>
  <memory unit='KiB'>4194304</memory>
  <currentMemory unit='KiB'>4194304</currentMemory>
  <vcpu placement='static'>2</vcpu>
  <os>
    <type arch='x86_64' machine='pc-q35-8.2'>hvm</type>
    <boot dev='hd'/>
  </os>
  <devices>
    <emulator>/usr/bin/qemu-system-x86_64</emulator>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2'/>
      <source file='/p/d.qcow2'/>
      <target dev='vda' bus='virtio'/>
      <address type='pci' domain='0x0000' bus='0x04' slot='0x00' function='0x0'/>
    </disk>
    <interface type='network'>
      <mac address='52:54:00:12:34:56'/>
      <source network='runner' bridge='virbr1'/>
      <target dev='vnet3'/>
      <model type='virtio'/>
      <address type='pci' domain='0x0000' bus='0x01' slot='0x00' function='0x0'/>
    </interface>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source>
        <address domain='0x0000' bus='0x0A' slot='0x00' function='0x1'/>
      </source>
      <address type='pci' domain='0x0000' bus='0x00' slot='0x07' function='0x0'/>
    </hostdev>
  </devices>
</domain>`

func TestParseRealDomainXML(t *testing.T) {
	info, err := parseDomainXML(realDomainXML)
	if err != nil || info.Name != "job-a-1" || info.Prefix != "job-" {
		t.Fatalf("got %+v %v", info, err)
	}
	if mac, err := parseDomainMAC(realDomainXML); err != nil || mac != "52:54:00:12:34:56" {
		t.Fatalf("mac %q %v", mac, err)
	}
	if got, err := parseHostdevAddresses(realDomainXML); err != nil || !slices.Equal(got, []string{"0000:0a:00.1"}) {
		t.Fatalf("hostdevs %v %v", got, err)
	}
}

// A domain the plugin does not own, with device kinds it never builds.
// ListDomains parses every domain on the host, so none may make parsing fail.
const foreignDomainXML = `<domain type='lxc' id='3'><name>c1</name><memory unit='KiB'>1</memory><os><type arch='x86_64'>exe</type><init>/sbin/init</init></os>
<devices>
<filesystem type='mount' accessmode='passthrough'><source dir='/x'/><target dir='/'/></filesystem>
<interface type='ethernet'><mac address='aa:bb:cc:dd:ee:ff'/><target dev='veth0'/></interface>
<interface type='vhostuser'><source type='unix' path='/tmp/s' mode='server'/><model type='virtio'/></interface>
<interface type='hostdev'><source><address type='pci' domain='0x0000' bus='0x05' slot='0x10' function='0x1'/></source></interface>
<disk type='vhostuser' device='disk'><driver name='qemu' type='raw'/><source type='unix' path='/tmp/v'/><target dev='vdb' bus='virtio'/></disk>
<disk type='nvme' device='disk'><driver name='qemu' type='raw'/><source type='pci' managed='yes' namespace='1'><address domain='0x0000' bus='0x01' slot='0x00' function='0x0'/></source><target dev='vdc' bus='virtio'/></disk>
<hostdev mode='subsystem' type='mdev' model='vfio-pci'><source><address uuid='aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee'/></source></hostdev>
<hostdev mode='subsystem' type='pci' managed='yes'><driver name='vfio'/><source><address domain='0x0000' bus='0x0a' slot='0x00' function='0x1'/></source><rom bar='off'/></hostdev>
<hostdev mode='capabilities' type='misc' managed='yes'><source><char>/dev/x</char></source></hostdev>
<graphics type='spice' autoport='yes' listen='0.0.0.0'><listen type='address' address='0.0.0.0'/><image compression='off'/></graphics>
<video><model type='qxl' ram='65536' vram='65536' vgamem='16384' heads='1' primary='yes'/><address type='pci' domain='0x0000' bus='0x00' slot='0x02' function='0x0'/></video>
<controller type='usb' index='0' model='qemu-xhci'><address type='pci' domain='0x0000' bus='0x02' slot='0x00' function='0x0'/></controller>
<controller type='pci' index='1' model='pcie-root-port'><model name='pcie-root-port'/><target chassis='1' port='0x10'/><address type='pci' domain='0x0000' bus='0x00' slot='0x02' function='0x0' multifunction='on'/></controller>
<memballoon model='virtio'><address type='ccw' cssid='0xfe' ssid='0x0' devno='0x0000'/></memballoon>
<channel type='spicevmc'><target type='virtio' name='com.redhat.spice.0'/></channel>
<watchdog model='itco' action='reset'/>
<smartcard mode='passthrough' type='spicevmc'/>
<redirdev bus='usb' type='spicevmc'/>
<input type='tablet' bus='usb'><address type='usb' bus='0' port='1'/></input>
<sound model='ich9'/><panic model='isa'><address type='isa' iobase='0x505'/></panic>
</devices><seclabel type='dynamic' model='apparmor' relabel='yes'/></domain>`

func TestParseForeignDomain(t *testing.T) {
	info, err := parseDomainXML(foreignDomainXML)
	if err != nil || info.Name != "c1" || info.Prefix != "" {
		t.Fatalf("got %+v %v", info, err)
	}
	if mac, err := parseDomainMAC(foreignDomainXML); err != nil || mac != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("mac %q %v", mac, err)
	}
	if got, err := parseHostdevAddresses(foreignDomainXML); err != nil || !slices.Equal(got, []string{"0000:0a:00.1", "0000:05:10.1", "0000:01:00.0"}) {
		t.Fatalf("hostdevs %v %v", got, err)
	}
}

func TestParseRealVolumeFormat(t *testing.T) {
	const x = `<volume type='file'>
  <name>base.qcow2</name>
  <key>/var/lib/libvirt/images/base.qcow2</key>
  <capacity unit='bytes'>10737418240</capacity>
  <allocation unit='bytes'>1073741824</allocation>
  <target>
    <path>/var/lib/libvirt/images/base.qcow2</path>
    <format type='qcow2'/>
    <permissions><mode>0644</mode><owner>0</owner><group>0</group></permissions>
  </target>
</volume>`
	if f, err := parseVolumeFormat(x); err != nil || f != "qcow2" {
		t.Fatalf("got %q %v", f, err)
	}
}

// virsh domcapabilities for q35 on a QEMU 8 host with swtpm and vfio.
const realCapsXML = `<domainCapabilities>
  <path>/usr/bin/qemu-system-x86_64</path>
  <domain>kvm</domain>
  <machine>pc-q35-8.2</machine>
  <arch>x86_64</arch>
  <vcpu max='4096'/>
  <iothreads supported='yes'/>
  <os supported='yes'>
    <enum name='firmware'>
      <value>efi</value>
    </enum>
    <loader supported='yes'>
      <value>/usr/share/OVMF/OVMF_CODE_4M.fd</value>
      <enum name='type'><value>rom</value><value>pflash</value></enum>
      <enum name='readonly'><value>yes</value><value>no</value></enum>
      <enum name='secure'><value>no</value><value>yes</value></enum>
    </loader>
  </os>
  <cpu>
    <mode name='host-passthrough' supported='yes'>
      <enum name='hostPassthroughMigratable'><value>on</value><value>off</value></enum>
    </mode>
  </cpu>
  <devices>
    <disk supported='yes'>
      <enum name='diskDevice'><value>disk</value><value>cdrom</value></enum>
      <enum name='bus'><value>virtio</value><value>sata</value></enum>
    </disk>
    <hostdev supported='yes'>
      <enum name='mode'><value>subsystem</value><value>capabilities</value></enum>
      <enum name='startupPolicy'><value>default</value><value>mandatory</value></enum>
      <enum name='subsysType'><value>usb</value><value>pci</value><value>scsi</value></enum>
      <enum name='capsType'><value>storage</value><value>misc</value><value>net</value></enum>
      <enum name='pciBackend'><value>default</value><value>vfio</value></enum>
    </hostdev>
    <rng supported='yes'>
      <enum name='model'><value>virtio</value></enum>
      <enum name='backendModel'><value>random</value><value>egd</value></enum>
    </rng>
    <tpm supported='yes'>
      <enum name='model'><value>tpm-tis</value><value>tpm-crb</value></enum>
      <enum name='backendModel'><value>passthrough</value><value>emulator</value></enum>
      <enum name='backendVersion'><value>2.0</value></enum>
    </tpm>
  </devices>
  <features>
    <gic supported='no'/>
  </features>
</domainCapabilities>`

func TestParseRealDomainCaps(t *testing.T) {
	c, err := parseDomainCaps(realCapsXML)
	if err != nil {
		t.Fatal(err)
	}
	want := DomainCaps{
		TPM: true, TPMModels: []string{"tpm-tis", "tpm-crb"},
		TPMBackends: []string{"passthrough", "emulator"}, TPMVersions: []string{"2.0"},
		PCIHostdev: true, PCIBackends: []string{"default", "vfio"},
	}
	if c.TPM != want.TPM || c.PCIHostdev != want.PCIHostdev ||
		!slices.Equal(c.TPMModels, want.TPMModels) || !slices.Equal(c.TPMBackends, want.TPMBackends) ||
		!slices.Equal(c.TPMVersions, want.TPMVersions) || !slices.Equal(c.PCIBackends, want.PCIBackends) {
		t.Fatalf("got %+v\nwant %+v", c, want)
	}
}

// virsh nodedev-dumpxml for a GPU bound to vfio-pci, with its audio function
// in the same IOMMU group.
const realNodeDevXML = `<device>
  <name>pci_0000_03_00_0</name>
  <path>/sys/devices/pci0000:00/0000:00:01.1/0000:03:00.0</path>
  <parent>pci_0000_00_01_1</parent>
  <driver>
    <name>vfio-pci</name>
  </driver>
  <capability type='pci'>
    <class>0x030000</class>
    <domain>0</domain>
    <bus>3</bus>
    <slot>0</slot>
    <function>0</function>
    <product id='0x2684'>AD102 [GeForce RTX 4090]</product>
    <vendor id='0x10de'>NVIDIA Corporation</vendor>
    <iommuGroup number='14'>
      <address domain='0x0000' bus='0x03' slot='0x00' function='0x0'/>
      <address domain='0x0000' bus='0x03' slot='0x00' function='0x1'/>
    </iommuGroup>
    <pci-express>
      <link validity='cap' port='0' speed='16' width='16'/>
      <link validity='sta' speed='16' width='16'/>
    </pci-express>
  </capability>
</device>`

func TestParseRealNodeDevice(t *testing.T) {
	d, err := parseNodeDevice(realNodeDevXML)
	if err != nil {
		t.Fatal(err)
	}
	if d.Driver != "vfio-pci" || d.Class != "0x030000" || d.Group != 14 ||
		!slices.Equal(d.Peers, []string{"0000:03:00.0", "0000:03:00.1"}) {
		t.Fatalf("got %+v", d)
	}
	const unbound = `<device><name>pci_0000_00_1f_3</name><parent>computer</parent>
<capability type='pci'><class>0x040300</class><domain>0</domain><bus>0</bus><slot>31</slot><function>3</function></capability></device>`
	d, err = parseNodeDevice(unbound)
	if err != nil || d.Driver != "" || d.Group != -1 || len(d.Peers) != 0 {
		t.Fatalf("device without a group: %+v %v", d, err)
	}
}
