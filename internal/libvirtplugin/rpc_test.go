package libvirtplugin

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/digitalocean/go-libvirt"
)

// Procedure numbers of libvirt's remote protocol.
const (
	procConnectOpen             = 1
	procConnectClose            = 2
	procDomainDestroy           = 12
	procDomainGetXMLDesc        = 14
	procDomainLookupByName      = 23
	procAuthList                = 66
	procStoragePoolLookupByName = 84
	procStorageVolCreateXML     = 93
	procStorageVolDelete        = 94
	procStorageVolLookupByName  = 95
	procStorageVolGetPath       = 100
	procStorageVolCreateXMLFrom = 125
	procDomainGetState          = 212
	procDomainSetMetadata       = 264
	procConnectListAllDomains   = 273
	procDomainInterfaceAddrs    = 353
)

// wireLibvirt answers the real client over libvirt's wire protocol, so that
// what the client makes of libvirt's own error codes is tested without a
// libvirtd. A procedure succeeds unless fail names an error code for it.
type wireLibvirt struct {
	fail map[uint32]libvirt.ErrorNumber
	// domains is what the connection lists.
	domains []wireDomain
	calls   []uint32
}

type wireDomain struct {
	name, xml string
	// readErr fails reading the domain's XML.
	readErr libvirt.ErrorNumber
}

func (w *wireLibvirt) Dial() (net.Conn, error) {
	client, server := net.Pipe()
	go w.serve(server)
	return client, nil
}

func (w *wireLibvirt) client(t *testing.T) *libvirtClient {
	t.Helper()
	c := &libvirtClient{
		uri: &url.URL{Scheme: "test"},
		dial: func(u *url.URL) (*libvirt.Libvirt, error) {
			l := libvirt.NewWithDialer(w)
			return l, l.ConnectToURI(libvirt.ConnectURI(u.String()))
		},
		live: (*libvirt.Libvirt).IsConnected, hangup: (*libvirt.Libvirt).Disconnect,
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (w *wireLibvirt) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	for {
		// A packet is its length, six header words and the payload.
		head := make([]byte, 28)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		args := make([]byte, binary.BigEndian.Uint32(head)-28)
		if _, err := io.ReadFull(conn, args); err != nil {
			return
		}
		proc := binary.BigEndian.Uint32(head[12:])
		payload, code := w.answer(proc, args)
		var status uint32
		if code != 0 {
			// Code, domain, the message with its presence word, and level.
			payload, status = xdr(uint32(code), uint32(0), uint32(1), "refused", uint32(2)), 1
		}
		binary.BigEndian.PutUint32(head, uint32(28+len(payload)))
		binary.BigEndian.PutUint32(head[16:], 1)
		binary.BigEndian.PutUint32(head[24:], status)
		if _, err := conn.Write(append(head, payload...)); err != nil {
			return
		}
	}
}

func (w *wireLibvirt) answer(proc uint32, args []byte) ([]byte, libvirt.ErrorNumber) {
	const uuid = "0123456789abcdef"
	switch proc {
	case procAuthList:
		return xdr(uint32(1), uint32(0)), 0
	case procConnectOpen, procConnectClose:
		return nil, 0
	}
	w.calls = append(w.calls, proc)
	if code := w.fail[proc]; code != 0 {
		return nil, code
	}
	switch proc {
	case procDomainLookupByName:
		return xdr("vm", []byte(uuid), uint32(1)), 0
	case procStoragePoolLookupByName:
		return xdr("pool", []byte(uuid)), 0
	case procStorageVolLookupByName, procStorageVolCreateXML, procStorageVolCreateXMLFrom:
		return xdr("pool", "vm", "/pool/vm"), 0
	case procStorageVolGetPath:
		return xdr("/pool/vm"), 0
	case procDomainGetState:
		return xdr(uint32(libvirt.DomainRunning), uint32(0)), 0
	case procConnectListAllDomains:
		out := xdr(uint32(len(w.domains)))
		for _, d := range w.domains {
			out = append(out, xdr(d.name, []byte(uuid), uint32(1))...)
		}
		return append(out, xdr(uint32(len(w.domains)))...), 0
	case procDomainInterfaceAddrs:
		return xdr(uint32(0)), 0
	case procDomainGetXMLDesc:
		i := slices.IndexFunc(w.domains, func(d wireDomain) bool { return bytes.HasPrefix(args, xdr(d.name)) })
		return xdr(w.domains[i].xml), w.domains[i].readErr
	}
	return nil, 0
}

// xdr encodes words, strings and fixed-size opaque bytes.
func xdr(values ...any) []byte {
	var out []byte
	for _, v := range values {
		switch v := v.(type) {
		case uint32:
			out = binary.BigEndian.AppendUint32(out, v)
		case string:
			out = binary.BigEndian.AppendUint32(out, uint32(len(v)))
			out = append(out, v...)
			out = append(out, make([]byte, -len(v)&3)...)
		case []byte:
			out = append(out, v...)
		}
	}
	return out
}

// An operation may say that an object is gone only when libvirt says so: the
// callers then forget it, so any other failure read that way leaks a VM or a
// volume, or gives up on a guest that is still booting.
func TestOnlyAMissingObjectReadsAsNotFound(t *testing.T) {
	ctx := context.Background()
	destroy := func(c *libvirtClient) error { return c.DestroyDomain(ctx, "vm") }
	deleteVolume := func(c *libvirtClient) error { return c.DeleteVolume(ctx, "pool", "vm") }
	setLease := func(c *libvirtClient) error { return c.SetLease(ctx, "vm", "<lease/>") }
	running := func(c *libvirtClient) error { _, err := c.DomainRunning(ctx, "vm"); return err }
	addresses := func(c *libvirtClient) error { _, err := c.GuestAddresses(ctx, "vm"); return err }
	for _, tc := range []struct {
		name string
		op   func(*libvirtClient) error
		proc uint32
		code libvirt.ErrorNumber
		gone bool
	}{
		{"destroy, no such domain", destroy, procDomainLookupByName, libvirt.ErrNoDomain, true},
		{"destroy, lookup failed", destroy, procDomainLookupByName, libvirt.ErrInternalError, false},
		{"destroy, domain ended meanwhile", destroy, procDomainDestroy, libvirt.ErrNoDomain, true},
		{"destroy, domain no longer running", destroy, procDomainDestroy, libvirt.ErrOperationInvalid, true},
		{"destroy, process will not die", destroy, procDomainDestroy, libvirt.ErrSystemError, false},
		{"delete, no such volume", deleteVolume, procStorageVolLookupByName, libvirt.ErrNoStorageVol, true},
		{"delete, volume lookup failed", deleteVolume, procStorageVolLookupByName, libvirt.ErrInternalError, false},
		{"delete, no such pool", deleteVolume, procStoragePoolLookupByName, libvirt.ErrNoStoragePool, false},
		{"delete, pool not active", deleteVolume, procStorageVolLookupByName, libvirt.ErrOperationInvalid, false},
		{"delete, volume went meanwhile", deleteVolume, procStorageVolDelete, libvirt.ErrNoStorageVol, true},
		{"delete, volume in use", deleteVolume, procStorageVolDelete, libvirt.ErrOperationInvalid, false},
		{"lease, no such domain", setLease, procDomainLookupByName, libvirt.ErrNoDomain, true},
		{"lease, domain ended meanwhile", setLease, procDomainSetMetadata, libvirt.ErrOperationInvalid, true},
		{"lease, write timed out", setLease, procDomainSetMetadata, libvirt.ErrOperationTimeout, false},
		{"state, domain ended meanwhile", running, procDomainGetState, libvirt.ErrNoDomain, true},
		{"state, read failed", running, procDomainGetState, libvirt.ErrInternalError, false},
		{"addresses, domain ended meanwhile", addresses, procDomainGetXMLDesc, libvirt.ErrNoDomain, true},
		{"addresses, domain ended before the answer", addresses, procDomainInterfaceAddrs, libvirt.ErrNoDomain, true},
		{"addresses, guest agent not up", addresses, procDomainInterfaceAddrs, libvirt.ErrAgentUnresponsive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &wireLibvirt{
				domains: []wireDomain{{name: "vm", xml: "<domain><name>vm</name></domain>"}},
				fail:    map[uint32]libvirt.ErrorNumber{tc.proc: tc.code},
			}
			err := tc.op(w.client(t))
			if err == nil || errors.Is(err, ErrNotFound) != tc.gone {
				t.Fatalf("err=%v, want not found: %t", err, tc.gone)
			}
			if !slices.Contains(w.calls, tc.proc) {
				t.Fatalf("called %v, never %d", w.calls, tc.proc)
			}
			w.fail = nil
			if err := tc.op(w.client(t)); err != nil {
				t.Fatalf("without the fault: %v", err)
			}
		})
	}
}

// Update takes a volume whose domain is not listed for an orphan, and the
// device and memory checks take an unlisted domain's share for free, so a
// domain may be missing from a listing only when it is gone.
func TestListingDropsOnlyDomainsThatAreGone(t *testing.T) {
	ctx := context.Background()
	named := func(name string) string { return "<domain><name>" + name + "</name></domain>" }
	for name, list := range map[string]func(*libvirtClient) (int, error){
		"ListDomains":      func(c *libvirtClient) (int, error) { d, err := c.ListDomains(ctx, "job-"); return len(d), err },
		"ActiveDomainsXML": func(c *libvirtClient) (int, error) { d, err := c.ActiveDomainsXML(ctx); return len(d), err },
	} {
		w := &wireLibvirt{domains: []wireDomain{
			{name: "job-a", xml: named("job-a")},
			{name: "job-b", readErr: libvirt.ErrNoDomain},
			{name: "job-c", xml: named("job-c")},
		}}
		if n, err := list(w.client(t)); n != 2 || err != nil {
			t.Errorf("%s with one domain gone: %d, %v", name, n, err)
		}
		w.domains[1].readErr = libvirt.ErrInternalError
		if n, err := list(w.client(t)); err == nil {
			t.Errorf("%s hid that a domain could not be read, listing %d", name, n)
		}
	}
}

// The caller learns only the path, so a volume whose path cannot be read would
// be left with nobody knowing of it.
func TestVolumeWithoutAPathIsDeleted(t *testing.T) {
	ctx := context.Background()
	for name, create := range map[string]func(*libvirtClient) (string, error){
		"CreateVolume": func(c *libvirtClient) (string, error) { return c.CreateVolume(ctx, "pool", "vm", "<volume/>") },
		"CloneVolume":  func(c *libvirtClient) (string, error) { return c.CloneVolume(ctx, "pool", "tmpl", "vm", "<volume/>") },
	} {
		w := &wireLibvirt{}
		if path, err := create(w.client(t)); path != "/pool/vm" || err != nil || slices.Contains(w.calls, procStorageVolDelete) {
			t.Errorf("%s = %q, %v after calls %v", name, path, err, w.calls)
		}
		w = &wireLibvirt{fail: map[uint32]libvirt.ErrorNumber{procStorageVolGetPath: libvirt.ErrInternalError}}
		if _, err := create(w.client(t)); err == nil || !slices.Contains(w.calls, procStorageVolDelete) {
			t.Errorf("%s without a path: err=%v after calls %v, want the volume deleted", name, err, w.calls)
		}
	}
}

func TestReapThroughTheRealClient(t *testing.T) {
	fakeProc(t)
	lease, err := xml.Marshal(vmLease{Daemon: daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}, Pool: "pool", Expires: 1})
	if err != nil {
		t.Fatal(err)
	}
	s := fullSpec()
	s.Name, s.LeaseXML = "job-"+prefixTag("job-")+"-00000001", string(lease)
	doc, err := domainXML(s)
	if err != nil {
		t.Fatal(err)
	}
	w := &wireLibvirt{domains: []wireDomain{{name: s.Name, xml: doc}}}
	var out bytes.Buffer
	if err := reap(context.Background(), w.client(t), &out); err != nil || !strings.Contains(out.String(), "removed "+s.Name) {
		t.Fatalf("err=%v printed %q", err, out.String())
	}
	n := 0
	for _, p := range w.calls {
		if p == procStorageVolDelete {
			n++
		}
	}
	if !slices.Contains(w.calls, procDomainDestroy) || n != 2 {
		t.Fatalf("calls %v, want the domain destroyed and both volumes deleted", w.calls)
	}
}
