package libvirtplugin

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// The targets here search for input that removes a VM that should live, or
// counts one as smaller than it is. go test runs their seeds; to search:
//
//	go test ./internal/libvirtplugin -run '^$' -fuzz '^FuzzRemoval$' -fuzztime 60s -fuzzminimizetime 10x
//
// Without the last flag most of the time goes into shrinking inputs.

const (
	// Both are above any pid a kernel hands out. listedPID has an entry in the
	// fake /proc, with start time 100.
	listedPID = 1 << 29
	noPID     = 1 << 30
)

// stated returns the text of every element of doc at path, read token by token
// rather than through the structs under test. An element of the path is a
// local name, or a namespace, a space and a local name.
func stated(doc string, path ...string) []string {
	var out []string
	dec := xml.NewDecoder(strings.NewReader(doc))
	depth, matched := 0, 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return out
		}
		switch tok := tok.(type) {
		case xml.StartElement:
			if matched == depth && depth < len(path) {
				ns, local, ok := strings.Cut(path[depth], " ")
				if !ok {
					ns, local = tok.Name.Space, path[depth]
				}
				if tok.Name.Space == ns && tok.Name.Local == local {
					matched++
				}
			}
			depth++
			if depth == len(path) && matched == depth {
				out = append(out, "")
			}
		case xml.CharData:
			if depth == len(path) && matched == depth {
				out[len(out)-1] += string(tok)
			}
		case xml.EndElement:
			if matched == depth {
				matched--
			}
			if depth--; depth == 0 {
				return out
			}
		}
	}
}

// FuzzLeaseMetadata reaps a VM with arbitrary metadata, long after any usual
// lease ran out. Only a lease that states every value may remove it, and a
// lease that is read must survive being written again.
func FuzzLeaseMetadata(f *testing.F) {
	const instance = `<instance xmlns="urn:fleeting-plugin-libvirt:v1"><prefix>job-</prefix></instance>`
	for _, pid := range []int{listedPID, noPID} {
		full, err := xml.Marshal(vmLease{Daemon: daemon{PID: pid, Start: 100, PIDNS: testPIDNS}, Pool: "pool", Expires: 1})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(instance + string(full))
		f.Add(string(full))
		for _, lease := range unreadableLeases(pid) {
			f.Add(instance + lease)
		}
	}
	f.Add(instance)
	f.Add(instance + `<l:lease xmlns:l="` + leaseNS + `"><l:daemon><l:pid> 536870912 </l:pid><l:start>99</l:start><l:pidns>pid:[1]</l:pidns></l:daemon><l:pool>a&amp;b</l:pool><l:expires>1</l:expires></l:lease>`)
	f.Add(instance + `<lease xmlns="urn:other"><daemon><pid>1073741824</pid><start>1</start><pidns>pid:[1]</pidns></daemon><pool>pool</pool><expires>1</expires></lease>`)
	f.Add(instance + `<lease xmlns="` + leaseNS + `"><daemon><pid>1073741824</pid><start>1</start><pidns>pid:[1]</pidns></daemon><pool>pool</pool><expires>9223372036854775807</expires></lease>`)

	fakeProc(f)
	writeStat(f, listedPID, "S", 100)
	const now = 1 << 40
	setUptime(f, now)
	f.Fuzz(func(t *testing.T, metadata string) {
		doc := "<domain type='kvm'><name>job-a</name><metadata>" + metadata + "</metadata></domain>"
		lease := []string{"domain", "metadata", leaseNS + " lease"}
		if len(stated(doc, lease...)) > 1 {
			t.Skip("libvirt keeps one metadata element per namespace")
		}
		d, err := parseDomainXML(doc)
		if err != nil {
			return
		}
		client := newFake()
		client.domains[d.Name] = &fakeDomain{info: d, xml: doc, running: true}
		_ = reap(context.Background(), client, io.Discard)
		removed := len(client.domains) == 0

		l := d.Lease
		if l == nil {
			if removed {
				t.Fatalf("removed without a lease: %v", d.LeaseErr)
			}
			return
		}
		states := func(want string, path ...string) bool {
			return slices.ContainsFunc(stated(doc, append(lease, path...)...), func(s string) bool {
				return s == want || strings.TrimLeft(strings.TrimSpace(s), "+0") == want
			})
		}
		if l.Daemon.PID <= 0 || !states(strconv.Itoa(l.Daemon.PID), "daemon", "pid") ||
			l.Daemon.Start == 0 || !states(strconv.FormatUint(l.Daemon.Start, 10), "daemon", "start") ||
			l.Daemon.PIDNS == "" || !states(l.Daemon.PIDNS, "daemon", "pidns") ||
			l.Pool == "" || !states(l.Pool, "pool") ||
			l.Expires == 0 || l.Expires > 0 && !states(strconv.FormatInt(l.Expires, 10), "expires") {
			t.Fatalf("read a value the lease does not state: %+v", *l)
		}
		out, err := xml.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := parseLease([]byte("<metadata>" + string(out) + "</metadata>")); err != nil || again == nil || *again != *l {
			t.Fatalf("read %+v, wrote %s, read back %+v, %v", *l, out, again, err)
		}
		if !removed {
			return
		}
		if l.Expires > now-reapMargin {
			t.Fatalf("removed at %d on a lease up to %d", now, l.Expires)
		}
		if l.Daemon.PIDNS != testPIDNS || l.Daemon.PID == listedPID && l.Daemon.Start == 100 {
			t.Fatalf("removed under %+v, which is not known to be gone", l.Daemon)
		}
		if !slices.Contains(stated(doc, "domain", "metadata", "urn:fleeting-plugin-libvirt:v1 instance", "prefix"), d.Prefix) {
			t.Fatal("removed a VM the plugin did not mark")
		}
	})
}

// FuzzLeaseRoundTrip writes a lease the way the plugin does, in a whole domain,
// and reads it back. One that lacks a value is written but not read.
func FuzzLeaseRoundTrip(f *testing.F) {
	f.Add(listedPID, uint64(100), testPIDNS, "pool", int64(600))
	f.Add(int(math.MaxInt32), uint64(math.MaxUint64), "pid:[4026531836]", " a<b>&\"'\r\n\t]]> ", int64(math.MaxInt64/int64(time.Second)))
	f.Add(0, uint64(100), testPIDNS, "pool", int64(600))
	f.Add(-listedPID, uint64(100), testPIDNS, "pool", int64(600))
	f.Add(listedPID, uint64(0), testPIDNS, "pool", int64(600))
	f.Add(listedPID, uint64(100), "", "pool", int64(600))
	f.Add(listedPID, uint64(100), testPIDNS, "", int64(600))
	fakeProc(f)
	f.Fuzz(func(t *testing.T, pid int, start uint64, pidns, pool string, seconds int64) {
		if seconds <= 0 || seconds > math.MaxInt64/int64(time.Second) {
			t.Skip("not a reap_after")
		}
		for _, r := range pidns + " " + pool {
			if r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == utf8.RuneError || r > 0xfffd && r < 0x10000 {
				t.Skip("not text XML can hold")
			}
		}
		g := &InstanceGroup{daemon: daemon{PID: pid, Start: start, PIDNS: pidns}, Config: Config{PoolName: pool, reapAfter: time.Duration(seconds) * time.Second}}
		s := fullSpec()
		var err error
		if s.LeaseXML, err = g.leaseXML(); err != nil {
			t.Fatal(err)
		}
		doc, err := domainXML(s)
		if err != nil {
			t.Fatal(err)
		}
		d, err := parseDomainXML(doc)
		if err != nil || d.Name != s.Name || d.Prefix != s.Prefix {
			t.Fatalf("read %+v, %v", d, err)
		}
		if pid <= 0 || start == 0 || pidns == "" || pool == "" {
			if d.Lease != nil || d.LeaseErr == nil {
				t.Fatalf("read a lease that lacks a value: %+v from %s", d.Lease, s.LeaseXML)
			}
			return
		}
		if d.LeaseErr != nil || d.Lease == nil {
			t.Fatalf("read back %v, %v from %s", d.Lease, d.LeaseErr, s.LeaseXML)
		}
		got := *d.Lease
		got.XMLName = xml.Name{}
		if want := (vmLease{Daemon: g.daemon, Pool: pool, Expires: testUptime + seconds}); got != want {
			t.Fatalf("read back %+v, want %+v", got, want)
		}
	})
}

// FuzzRemoval compares reap and Update with the documented rule: a VM goes only
// when its lease is complete and ran out, and its daemon is known to be gone.
func FuzzRemoval(f *testing.F) {
	const states = "SRDTtIZX"
	const live, dead, hidden = 0, 1, 2
	const ranOut = testUptime - reapMargin
	f.Add(uint8(dead), uint64(100), testPIDNS, int64(ranOut), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(dead), uint64(100), testPIDNS, int64(ranOut+1), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(dead), uint64(100), testPIDNS, int64(testUptime+1), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(dead), uint64(100), testPIDNS, int64(math.MaxInt64), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(dead), uint64(100), testPIDNS, int64(math.MinInt64), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(dead), uint64(100), "pid:[11]", int64(1), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(live), uint64(100), testPIDNS, int64(1), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(live), uint64(99), testPIDNS, int64(1), int64(testUptime), uint8(0), uint8(0))
	f.Add(uint8(live), uint64(100), testPIDNS, int64(1), int64(testUptime), uint8(6), uint8(0))
	f.Add(uint8(live), uint64(100), testPIDNS, int64(1), int64(testUptime), uint8(7), uint8(0))
	f.Add(uint8(hidden), uint64(100), testPIDNS, int64(1), int64(testUptime), uint8(0), uint8(0))
	for i := range 5 {
		f.Add(uint8(live), uint64(100), testPIDNS, int64(1), int64(testUptime), uint8(0), uint8(1<<i))
		f.Add(uint8(dead), uint64(100), testPIDNS, int64(1), int64(testUptime), uint8(0), uint8(1<<i|1<<5))
	}
	fakeProc(f)
	// lacks names the values left out of the lease by its lower five bits, and
	// by the next bit whether their elements stay, empty.
	f.Fuzz(func(t *testing.T, which uint8, start uint64, pidns string, expires, now int64, state, lacks uint8) {
		if now < 0 {
			t.Skip("not an uptime")
		}
		st := states[int(state)%len(states)]
		writeStat(t, listedPID, string(st), 100)
		setUptime(t, now)
		pid := []int{live: listedPID, dead: noPID, hidden: os.Getpid()}[which%3]
		b, err := xml.Marshal(vmLease{Daemon: daemon{PID: pid, Start: start, PIDNS: pidns}, Pool: "pool", Expires: expires})
		if err != nil {
			t.Fatal(err)
		}
		lease := string(b)
		for i, tag := range []string{"pid", "start", "pidns", "pool", "expires"} {
			if lacks>>i&1 == 0 {
				continue
			}
			before, rest, _ := strings.Cut(lease, "<"+tag+">")
			_, after, _ := strings.Cut(rest, "</"+tag+">")
			if lacks>>5&1 == 1 {
				before += "<" + tag + "></" + tag + ">"
			}
			lease = before + after
		}

		complete := lacks&31 == 0 && start != 0 && pidns != "" && expires != 0
		gone := pidns == testPIDNS && (which%3 == dead || which%3 == live && (st == 'Z' || st == 'X' || start != 100))
		check := func(by string, f *fakeClient, name string, want bool) {
			t.Helper()
			if removed := f.domains[name] == nil; removed != want {
				t.Fatalf("%s at %d: removed=%t, want %t: pid %d in state %c, lease %s", by, now, removed, want, pid, st, lease)
			}
			if left := len(f.volumes); want && left != 0 || !want && left != 2 {
				t.Fatalf("%s: removed=%t but %d volumes left", by, want, left)
			}
		}

		client := newFake()
		name := client.addInstanceWithLeaseXML(t, "00000001", lease)
		err = reap(context.Background(), client, io.Discard)
		check("reap", client, name, complete && gone && expires <= now-reapMargin)
		if !complete && err == nil {
			t.Fatalf("reap reported no error for lease %s", lease)
		}

		for _, reapAfter := range []time.Duration{0, 10 * time.Minute} {
			client := newFake()
			name := client.addInstanceWithLeaseXML(t, "00000001", lease)
			g := &InstanceGroup{client: client, log: hclog.NewNullLogger(),
				daemon: daemon{PID: listedPID + 1, Start: 1, PIDNS: testPIDNS},
				Config: Config{PoolName: "pool", NamePrefix: "job-", NVRAMTemplate: "tmpl", reapAfter: reapAfter}}
			if err := g.Update(context.Background(), func(string, provider.State) {}); err != nil {
				t.Fatal(err)
			}
			check(fmt.Sprintf("Update with reap_after %s", reapAfter), client, name, complete && gone && expires <= now)
		}
	})
}

// statLayout is the kernel's layout of /proc/PID/stat up to the field after the
// start time. strings.Fields splits on more than \s matches.
var statLayout = func() *regexp.Regexp {
	const space, field = `[\s\v\x{85}\pZ]`, `[^\s\v\x{85}\pZ)]+`
	return regexp.MustCompile(`(?s)^.*\)` + space + `*(` + field + `)(?:` + space + `+` + field + `){18}` + space + `+(` + field + `)` + space + `+` + field + `[^)]*$`)
}()

// FuzzDaemonGone reads arbitrary bytes as the stat file of a process that runs.
// Only a file in the kernel's layout may say that the daemon is gone.
func FuzzDaemonGone(f *testing.F) {
	const tail = " 7 7 7 7 7 7 7 7 7 7 7 7 7 7 7 7 7 7"
	for _, s := range []string{
		"7 (a) S" + tail + " 100 0 0\n",
		"7 (a) S" + tail + " 99 0 0\n",
		"7 (a) Z" + tail + " 100 0 0\n",
		"7 (a) X" + tail + " 100 0 0\n",
		"7 (a) R (b)) S" + tail + " 100 0 0\n",
		"7 (a) S" + tail + " -1 0 0\n",
		"7 (a) S" + tail + " 18446744073709551616 0 0\n",
		"7 (a) S" + tail + " 10",
		"7 (a) S" + tail + " 99\n",
		"7 (a) S" + tail + " 99 0 0)",
		"7 (a) Z",
		"7 (a",
		"7 a S" + tail + " 100 0 0\n",
		"",
	} {
		f.Add([]byte(s))
	}
	fakeProc(f)
	pid := os.Getpid()
	writeStat(f, pid, "S", 100)
	f.Fuzz(func(t *testing.T, stat []byte) {
		if err := os.WriteFile(filepath.Join(procPath, strconv.Itoa(pid), "stat"), stat, 0o600); err != nil {
			t.Fatal(err)
		}
		gone, err := daemon{PID: pid, Start: 100, PIDNS: testPIDNS}.gone()
		m := statLayout.FindSubmatch(stat)
		if m == nil {
			if gone || err == nil {
				t.Fatalf("gone=%t err=%v from a file that is not a stat file", gone, err)
			}
			return
		}
		start, perr := strconv.ParseUint(string(m[2]), 10, 64)
		if perr != nil {
			if gone || err == nil {
				t.Fatalf("gone=%t err=%v from start time %s", gone, err, m[2])
			}
			return
		}
		if want := string(m[1]) == "Z" || string(m[1]) == "X" || start != 100; err != nil || gone != want {
			t.Fatalf("gone=%t err=%v, want %t: state %s, start %d", gone, err, want, m[1], start)
		}
	})
}

// FuzzCutStat cuts the stat file of a running daemon anywhere. What is left may
// be unreadable but never says that the daemon is gone.
func FuzzCutStat(f *testing.F) {
	for cut := range uint16(64) {
		f.Add("a) Z (b", uint64(12345), cut)
	}
	fakeProc(f)
	pid := os.Getpid()
	writeStat(f, pid, "S", 100)
	path := filepath.Join(procPath, strconv.Itoa(pid), "stat")
	f.Fuzz(func(t *testing.T, comm string, start uint64, cut uint16) {
		if len(comm) > 63 || len(strings.Fields(comm)) > 15 {
			t.Skip("longer than the kernel lets a command name be")
		}
		whole := fmt.Appendf(nil, "%d (%s) S%s %d 0 0\n", pid, comm, strings.Repeat(" 7", 18), start)
		if err := os.WriteFile(path, whole[:min(int(cut), len(whole))], 0o600); err != nil {
			t.Fatal(err)
		}
		gone, err := daemon{PID: pid, Start: start, PIDNS: testPIDNS}.gone()
		if gone || err != nil && int(cut) >= len(whole) {
			t.Fatalf("gone=%t err=%v after %d of %d bytes", gone, err, cut, len(whole))
		}
	})
}

var (
	uptimeLayout = regexp.MustCompile(`^[\s\v\x{85}\pZ]*([+-]?\d+)`)
	// The kernel fixes the unit, so it is not checked.
	availableLayout = regexp.MustCompile(`(?m)^MemAvailable:[\s\v\x{85}\pZ]*([+-]?\d+)`)
)

// FuzzProcNumbers reads arbitrary bytes as /proc/uptime and /proc/meminfo. A
// number that is not there, or does not fit, is an error and not a zero.
func FuzzProcNumbers(f *testing.F) {
	for _, s := range []string{
		"10000.42 1234.56\n",
		"MemTotal:       32000000 kB\nMemFree:         1000000 kB\nMemAvailable:   20000000 kB\n",
		"MemTotal:       32000000 kB\nMemFree:         1000000 kB\n",
		"MemAvailable: kB\n",
		"MemAvailable:   99999999999999999999 kB\n",
		"99999999999999999999.42 1\n",
		".42",
		"",
	} {
		f.Add([]byte(s))
	}
	fakeProc(f)
	writeMeminfo(f, "")
	f.Fuzz(func(t *testing.T, body []byte) {
		for _, path := range []string{filepath.Join(procPath, "uptime"), meminfoPath} {
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		states := func(layout *regexp.Regexp, ok func(int64) bool) bool {
			return slices.ContainsFunc(layout.FindAllSubmatch(body, -1), func(m [][]byte) bool {
				n, err := strconv.ParseInt(string(m[1]), 10, 64)
				return err == nil && ok(n)
			})
		}
		if s, err := uptime(); err == nil && !states(uptimeLayout, func(n int64) bool { return n == s }) {
			t.Fatalf("uptime %d is not in the file", s)
		}
		if mib, err := memAvailableMiB(); err == nil && !states(availableLayout, func(n int64) bool { return n>>10 == int64(mib) }) {
			t.Fatalf("MemAvailable of %d MiB is not in the file", mib)
		}
	})
}

// FuzzDomainMemory reads an arbitrary domain. Its memory is what the document
// states in KiB, rounded up to a MiB, or an error: a size read as zero or too
// small would let an instance past the budget.
func FuzzDomainMemory(f *testing.F) {
	for _, s := range []string{
		"<memory unit='KiB'>2097152</memory><resource><partition>/machine/ci</partition></resource>",
		"<memory unit='KiB'>1</memory>",
		"<memory unit='KiB'>18446744073709551615</memory>",
		"<memory unit='KiB'>18446744073709551616</memory>",
		"<memory unit='KiB'></memory>",
		"<memory unit='KiB'> </memory>",
		"<memory unit='KiB'>0</memory>",
		"<memory unit='KiB'>-1</memory>",
		"<memory unit='GiB'>1</memory>",
		"<memory>1048576</memory>",
		"<currentMemory unit='KiB'>1048576</currentMemory>",
		"",
	} {
		f.Add("<domain type='kvm'><name>a</name>" + s + "</domain>")
	}
	f.Fuzz(func(t *testing.T, doc string) {
		d, err := parseDomainMemory(doc)
		if err != nil {
			return
		}
		if d.MemoryMiB <= 0 || !slices.ContainsFunc(stated(doc, "domain", "memory"), func(s string) bool {
			kib, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
			mib := uint64(d.MemoryMiB)
			return err == nil && mib-1 == (kib-1)/1024
		}) {
			t.Fatalf("read %d MiB, which the domain does not state", d.MemoryMiB)
		}
		var m struct {
			Memory struct {
				Unit string `xml:"unit,attr"`
			} `xml:"memory"`
		}
		if err := xml.Unmarshal([]byte(doc), &m); err != nil || m.Memory.Unit != "KiB" {
			t.Fatalf("read a size in %q as KiB, %v", m.Memory.Unit, err)
		}
		if d.Partition == "" {
			t.Fatal("read no partition: the domain would be charged to none")
		}
	})
}
