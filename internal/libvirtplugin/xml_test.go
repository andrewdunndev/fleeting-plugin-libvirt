package libvirtplugin

import (
	"slices"
	"strings"
	"testing"
)

func fullSpec() domainSpec {
	return domainSpec{
		Name: "job-a-1", Title: "t", Prefix: "job-", Partition: "/machine/ci",
		Network: "runner", DiskPath: "/p/d.qcow2", VCPU: 2, MemoryMiB: 4096,
		CredentialKey: "ssh.authorized_keys.root", AuthorizedKey: "ssh-ed25519 AAAA",
	}
}

func TestDomainXMLOptionalPartsAbsent(t *testing.T) {
	s := fullSpec()
	s.Partition, s.CredentialKey, s.AuthorizedKey, s.Title = "", "", "", ""
	got, _ := domainXML(s)
	for _, part := range []string{"<resource>", "<sysinfo", "<smbios", "<title>"} {
		if strings.Contains(got, part) {
			t.Errorf("%s present without its input: %s", part, got)
		}
	}
}

func TestDomainXMLEscapes(t *testing.T) {
	s := fullSpec()
	s.Title = `a<b>&"c"`
	got, _ := domainXML(s)
	if !strings.Contains(got, "<title>a&lt;b&gt;&amp;&#34;c&#34;</title>") {
		t.Fatalf("title not escaped: %s", got)
	}
	if info, err := parseDomainXML(got); err != nil || info.Name != "job-a-1" {
		t.Fatalf("escaped XML does not parse: %v %v", info, err)
	}
}

func TestParseDomainXMLReadsOwnership(t *testing.T) {
	ours, err := domainXML(fullSpec())
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseDomainXML(ours)
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "job-a-1" || info.Prefix != "job-" {
		t.Fatalf("got %+v", info)
	}
	other := `<domain><name>x</name><metadata><instance xmlns="urn:other"><prefix>job-</prefix></instance></metadata></domain>`
	if info, _ := parseDomainXML(other); info.Prefix != "" {
		t.Fatalf("foreign namespace read as ours: %+v", info)
	}
}

func TestParseVolumeFormat(t *testing.T) {
	f, err := parseVolumeFormat(`<volume><name>b</name><target><path>/p</path><format type='raw'/></target></volume>`)
	if err != nil || f != "raw" {
		t.Fatalf("got %q %v", f, err)
	}
}

func TestParseDomainMAC(t *testing.T) {
	x := `<domain><devices><interface type='network'><mac address='52:54:00:12:34:56'/><source network='default'/></interface></devices></domain>`
	if got, err := parseDomainMAC(x); err != nil || got != "52:54:00:12:34:56" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestDomainXMLNVRAMFormatFollowsTemplate(t *testing.T) {
	s := fullSpec()
	s.Firmware, s.NVRAMPath, s.NVRAMFormat = "efi", "/p/d.nvram", "raw"
	got, _ := domainXML(s)
	if !strings.Contains(got, `<nvram format="raw">/p/d.nvram</nvram>`) {
		t.Fatalf("nvram element: %s", got)
	}
	s.Firmware = "bios"
	if got, _ := domainXML(s); strings.Contains(got, "nvram") {
		t.Fatalf("bios domain carries nvram: %s", got)
	}
}

func TestDomainXMLTPM(t *testing.T) {
	s := fullSpec()
	s.TPM = true
	got, _ := domainXML(s)
	if !strings.Contains(got, "<tpm") {
		t.Fatalf("tpm element missing: %s", got)
	}
	if strings.Contains(got, "persistent_state") {
		t.Fatalf("tpm state must not persist: %s", got)
	}
	s.TPM = false
	if got, _ := domainXML(s); strings.Contains(got, "<tpm") {
		t.Fatalf("tpm element present without the key: %s", got)
	}
}

func TestParseDomainCaps(t *testing.T) {
	c, err := parseDomainCaps(fullCapsXML)
	if err != nil {
		t.Fatal(err)
	}
	if !c.TPM || !slices.Equal(c.TPMModels, []string{"tpm-tis", "tpm-crb"}) ||
		!slices.Equal(c.TPMBackends, []string{"passthrough", "emulator"}) ||
		!slices.Equal(c.TPMVersions, []string{"2.0"}) ||
		!c.PCIHostdev || !slices.Equal(c.PCIBackends, []string{"default", "vfio"}) {
		t.Fatalf("caps = %+v", c)
	}
	c, err = parseDomainCaps(`<domainCapabilities><devices><tpm supported='no'/><hostdev supported='yes'><enum name='subsysType'><value>usb</value></enum></hostdev></devices></domainCapabilities>`)
	if err != nil || c.TPM || c.PCIHostdev || len(c.TPMModels) != 0 {
		t.Fatalf("unsupported caps = %+v %v", c, err)
	}
	if _, err := parseDomainCaps("<domainCapabilities>"); err == nil {
		t.Fatal("malformed XML accepted")
	}
}

func TestDomainXMLNWFilter(t *testing.T) {
	s := fullSpec()
	s.NWFilter = "clean-traffic"
	s.NWFilterParams = map[string]string{"DHCPSERVER": "192.0.2.1", "CTRL_IP_LEARNING": "dhcp"}
	got, err := domainXML(s)
	if err != nil {
		t.Fatal(err)
	}
	i, j := strings.Index(got, `name="CTRL_IP_LEARNING"`), strings.Index(got, `name="DHCPSERVER"`)
	if i < 0 || j < i || !strings.Contains(got, `<filterref filter="clean-traffic">`) {
		t.Fatalf("filterref missing or parameters unsorted: %s", got)
	}
	s.NWFilter, s.NWFilterParams = "", nil
	if got, _ := domainXML(s); strings.Contains(got, "filterref") {
		t.Fatalf("filterref present without the key: %s", got)
	}
}
