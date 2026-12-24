package libvirtplugin

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const (
	testUptime = 10000
	testPIDNS  = "pid:[1]"
)

// fakeProc points procPath at a directory holding our PID namespace, the
// uptime and the entry of this process's parent, which Init takes for the
// daemon.
func fakeProc(t testing.TB) {
	t.Helper()
	old := procPath
	procPath = t.TempDir()
	t.Cleanup(func() { procPath = old })
	if err := os.MkdirAll(filepath.Join(procPath, "self/ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(testPIDNS, filepath.Join(procPath, "self/ns/pid")); err != nil {
		t.Fatal(err)
	}
	setUptime(t, testUptime)
	writeStat(t, os.Getppid(), "S", 100)
}

func setUptime(t testing.TB, s int64) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(procPath, "uptime"), fmt.Appendf(nil, "%d.42 1234.56\n", s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeStat(t testing.TB, pid int, state string, start uint64) {
	t.Helper()
	dir := filepath.Join(procPath, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%d (a) R (b) %s%s %d 0 0\n", pid, state, strings.Repeat(" 7", 18), start)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

// exitedPID returns the pid of a process that has exited and been waited for.
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.ProcessState.Pid()
}

// unreadableLeases returns a long expired lease of the given daemon once for
// each value it can lack, and one with a value that does not parse.
func unreadableLeases(pid int) []string {
	const open, end = `<lease xmlns="` + leaseNS + `">`, `</lease>`
	full := fmt.Sprintf(open+`<daemon><pid>%d</pid><start>100</start><pidns>`+testPIDNS+`</pidns></daemon><pool>pool</pool><expires>1</expires>`+end, pid)
	out := []string{open + end, strings.Replace(full, "<expires>1<", "<expires>soon<", 1)}
	for _, tag := range []string{"pid", "start", "pidns", "pool", "expires"} {
		before, rest, _ := strings.Cut(full, "<"+tag+">")
		_, after, _ := strings.Cut(rest, "</"+tag+">")
		out = append(out, before+after, before+"<"+tag+"></"+tag+">"+after)
	}
	return out
}

func leaseConfig() Config {
	c := baseConfig()
	c.ReapAfter = "10m"
	return c
}

// addInstance starts a domain of name_prefix "job-" with its two volumes. A nil
// lease adds none.
func (f *fakeClient) addInstance(t *testing.T, id string, lease *vmLease) string {
	t.Helper()
	if lease == nil {
		return f.addInstanceWithLeaseXML(t, id, "")
	}
	b, err := xml.Marshal(lease)
	if err != nil {
		t.Fatal(err)
	}
	return f.addInstanceWithLeaseXML(t, id, string(b))
}

func (f *fakeClient) addInstanceWithLeaseXML(t *testing.T, id, lease string) string {
	t.Helper()
	s := fullSpec()
	s.Name = "job-" + prefixTag("job-") + "-" + id
	s.LeaseXML = lease
	doc, err := domainXML(s)
	if err != nil {
		t.Fatal(err)
	}
	f.domains[s.Name] = &fakeDomain{info: parseDomainForTest(doc), xml: doc, running: true}
	f.volumes[s.Name], f.volumes[nvramName(s.Name)] = "", ""
	return s.Name
}

func TestInstanceIsLeasedFromCreation(t *testing.T) {
	fakeProc(t)
	g, f := newGroup(t, leaseConfig(), false)
	if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for _, d := range f.domains {
		want := vmLease{Daemon: daemon{PID: os.Getppid(), Start: 100, PIDNS: testPIDNS}, Pool: "pool", Expires: testUptime + 600}
		got := *d.info.Lease
		got.XMLName = xml.Name{}
		if got != want || d.info.Prefix != "job-" {
			t.Fatalf("got %+v under prefix %q, want %+v", got, d.info.Prefix, want)
		}
	}

	g, f = newGroup(t, baseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	for _, d := range f.domains {
		if d.info.Lease != nil {
			t.Fatalf("leased without reap_after: %+v", d.info.Lease)
		}
	}
}

func TestRunningDaemonWithUnreadableStatIsNotGone(t *testing.T) {
	fakeProc(t)
	d := daemon{PID: os.Getppid(), Start: 12345, PIDNS: testPIDNS}
	fields := strings.Repeat(" 7", 18)
	for name, stat := range map[string]string{
		"no command name":       "1 a S" + fields + " 12345 0 0\n",
		"cut in the start time": "1 (a) S" + fields + " 123",
	} {
		if err := os.WriteFile(filepath.Join(procPath, strconv.Itoa(d.PID), "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
		if gone, err := d.gone(); gone || err == nil || !strings.Contains(err.Error(), "cannot be read") {
			t.Errorf("%s: gone=%t err=%v", name, gone, err)
		}
	}
}

func TestInitWithReapAfterNeedsProc(t *testing.T) {
	old := procPath
	procPath = t.TempDir()
	t.Cleanup(func() { procPath = old })
	if err := initWith(t, leaseConfig(), newFake()); err == nil || !strings.Contains(err.Error(), "reap_after") {
		t.Fatalf("err=%v", err)
	}
	if err := initWith(t, baseConfig(), newFake()); err != nil {
		t.Fatalf("without reap_after: %v", err)
	}
}

func TestUpdateRenewsLeaseOlderThanAMinute(t *testing.T) {
	fakeProc(t)
	g, f := newGroup(t, leaseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	for _, step := range []struct {
		at     int64
		writes int
	}{{testUptime + 59, 0}, {testUptime + 60, 1}, {testUptime + 61, 1}, {testUptime + 5000, 2}} {
		setUptime(t, step.at)
		if got := states(t, g); len(got) != 1 || f.leaseWrites != step.writes {
			t.Fatalf("at %d: reported %v after %d renewals, want %d", step.at, got, f.leaseWrites, step.writes)
		}
	}
	f.setLeaseErr = errors.New("busy")
	setUptime(t, testUptime+6000)
	if got := states(t, g); len(got) != 1 {
		t.Fatalf("failed renewal hid the instance: %v", got)
	}
}

func TestUpdateClaimsBeforeItReports(t *testing.T) {
	fakeProc(t)
	g, f := newGroup(t, leaseConfig(), false)
	old := daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}
	leased := f.addInstance(t, "00000001", &vmLease{Daemon: old, Pool: "pool", Expires: testUptime + 1})
	bare := f.addInstance(t, "00000002", nil)
	var events []string
	f.onSetLease = func(name string) { events = append(events, "claim "+name) }
	if err := g.Update(context.Background(), func(name string, s provider.State) {
		events = append(events, string(s)+" "+name)
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"claim " + leased, "running " + leased, "claim " + bare, "running " + bare}
	if !slices.Equal(events, want) {
		t.Fatalf("got %v, want %v", events, want)
	}
	for name, d := range f.domains {
		if d.info.Lease.Daemon != g.daemon || d.info.Lease.Expires != testUptime+600 {
			t.Errorf("%s: %+v", name, d.info.Lease)
		}
	}
}

func TestUpdateFailsWhenItCannotClaim(t *testing.T) {
	fakeProc(t)
	g, f := newGroup(t, leaseConfig(), false)
	f.addInstance(t, "00000001", &vmLease{Daemon: daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}, Pool: "pool", Expires: testUptime + 1})
	f.setLeaseErr = errors.New("busy")
	err := g.Update(context.Background(), func(name string, s provider.State) { t.Errorf("reported %s as %s", name, s) })
	if err == nil || !strings.Contains(err.Error(), "claiming the lease") {
		t.Fatalf("err=%v", err)
	}
}

func TestUpdateNeverClaimsAnExpiredLease(t *testing.T) {
	fakeProc(t)
	dead := daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}
	elsewhere := dead
	elsewhere.PIDNS = "pid:[2]"
	writeStat(t, os.Getpid(), "S", 100)
	alive := daemon{PID: os.Getpid(), Start: 100, PIDNS: testPIDNS}
	for _, reapAfter := range []string{"10m", ""} {
		c := baseConfig()
		c.ReapAfter = reapAfter
		g, f := newGroup(t, c, false)
		gone := f.addInstance(t, "00000001", &vmLease{Daemon: dead, Pool: "pool", Expires: testUptime})
		f.addInstance(t, "00000002", &vmLease{Daemon: elsewhere, Pool: "pool", Expires: testUptime})
		f.addInstance(t, "00000003", &vmLease{Daemon: alive, Pool: "pool", Expires: testUptime})
		got := states(t, g)
		if len(got) != 1 || got[gone] != provider.StateDeleted {
			t.Errorf("reap_after %q: reported %v, want only %s, as deleted", reapAfter, got, gone)
		}
		if f.leaseWrites != 0 || len(f.domains) != 2 || len(f.volumes) != 5 {
			t.Errorf("reap_after %q: %d claims, domains %v, volumes %v", reapAfter, f.leaseWrites, f.domains, f.volumes)
		}
	}
}

func TestUpdateRemovesLeaseWhenReapAfterIsUnset(t *testing.T) {
	fakeProc(t)
	g, f := newGroup(t, baseConfig(), false)
	name := f.addInstance(t, "00000001", &vmLease{Daemon: daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}, Pool: "pool", Expires: testUptime + 1})
	if got := states(t, g); got[name] != provider.StateRunning {
		t.Fatalf("reported %v", got)
	}
	if d := f.domains[name].info; d.Lease != nil || d.Prefix != "job-" {
		t.Fatalf("left %+v", d)
	}
}

func TestHeartbeatRenewsTheLeaseOrFails(t *testing.T) {
	fakeProc(t)
	openPort(t)
	g, f := newGroup(t, leaseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	var name string
	for n := range f.domains {
		name = n
	}
	setUptime(t, testUptime+1)
	if err := g.Heartbeat(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if got := f.domains[name].info.Lease.Expires; got != testUptime+601 {
		t.Fatalf("lease expires at %d, want it renewed in full", got)
	}
	f.setLeaseErr = errors.New("busy")
	if err := g.Heartbeat(context.Background(), name); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("healthy without a renewed lease: %v", err)
	}
}

// Without the clock a lease can be neither written nor judged. An empty one
// would take the lease away, and a zero clock would make every lease look valid.
func TestUnreadableClockLeavesLeasesAlone(t *testing.T) {
	fakeProc(t)
	openPort(t)
	g, f := newGroup(t, leaseConfig(), false)
	if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	var name string
	for n := range f.domains {
		name = n
	}
	before := *f.domains[name].info.Lease
	if err := os.Remove(filepath.Join(procPath, "uptime")); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil || len(f.domains) != 1 || len(f.volumes) != 1 {
		t.Errorf("Increase = %d, %v, domains %v, volumes %v: started without a lease", n, err, f.domains, f.volumes)
	}
	err := g.Update(context.Background(), func(i string, s provider.State) { t.Errorf("reported %s as %s", i, s) })
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Update err=%v", err)
	}
	if err := g.Heartbeat(context.Background(), name); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Errorf("Heartbeat err=%v", err)
	}
	if got := f.domains[name].info.Lease; got == nil || *got != before || f.leaseWrites != 0 {
		t.Errorf("lease now %+v after %d writes, want %+v", got, f.leaseWrites, before)
	}
}

// Another daemon may hold an unreadable lease, and one such VM must not stop
// Update for the rest.
func TestUpdateLeavesOutAnUnreadableLease(t *testing.T) {
	for _, reapAfter := range []string{"10m", ""} {
		for _, lease := range unreadableLeases(exitedPID(t)) {
			fakeProc(t)
			c := baseConfig()
			c.ReapAfter = reapAfter
			g, f := newGroup(t, c, false)
			f.addInstanceWithLeaseXML(t, "00000001", lease)
			healthy := f.addInstance(t, "00000002", nil)
			got := states(t, g)
			if len(got) != 1 || got[healthy] != provider.StateRunning || len(f.domains) != 2 || len(f.volumes) != 4 {
				t.Errorf("reap_after %q, %s: reported %v, domains %v, volumes %v", reapAfter, lease, got, f.domains, f.volumes)
			}
		}
	}
}
