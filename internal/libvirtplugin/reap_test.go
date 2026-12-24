package libvirtplugin

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestReapRemovesOnlyExpiredLeasesOfDeadDaemons(t *testing.T) {
	fakeProc(t)
	alive := daemon{PID: os.Getppid(), Start: 100, PIDNS: testPIDNS}
	dead := daemon{PID: exitedPID(t), Start: 100, PIDNS: testPIDNS}
	zombie := daemon{PID: 1 << 30, Start: 100, PIDNS: testPIDNS}
	writeStat(t, zombie.PID, "Z", 100)
	reused := alive
	reused.Start = 99
	elsewhere := dead
	elsewhere.PIDNS = "pid:[2]"
	hidden := daemon{PID: os.Getpid(), Start: 100, PIDNS: testPIDNS}

	const expired = testUptime - reapMargin
	tests := []struct {
		name    string
		lease   *vmLease
		removed bool
		wantErr string
	}{
		{"no lease", nil, false, ""},
		{"daemon alive, lease expired", &vmLease{Daemon: alive, Expires: 1}, false, ""},
		{"daemon dead, lease valid", &vmLease{Daemon: dead, Expires: testUptime + 1}, false, ""},
		{"daemon dead, inside the margin", &vmLease{Daemon: dead, Expires: expired + 1}, false, ""},
		{"daemon dead, past the margin", &vmLease{Daemon: dead, Expires: expired}, true, ""},
		{"daemon dead, lease without end", &vmLease{Daemon: dead, Expires: math.MaxInt64}, false, ""},
		{"pid reused", &vmLease{Daemon: reused, Expires: expired}, true, ""},
		{"zombie", &vmLease{Daemon: zombie, Expires: expired}, true, ""},
		{"other PID namespace", &vmLease{Daemon: elsewhere, Expires: expired}, false, "another PID namespace"},
		{"hidden process", &vmLease{Daemon: hidden, Expires: expired}, false, "cannot be read"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			if tc.lease != nil {
				tc.lease.Pool = "pool"
			}
			name := f.addInstance(t, "00000001", tc.lease)
			var out bytes.Buffer
			err := reap(context.Background(), f, &out)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), name)) {
				t.Fatalf("err=%v, want mention of %q and the VM", err, tc.wantErr)
			}
			if _, up := f.domains[name]; up == tc.removed {
				t.Fatalf("domain up=%t, want removed=%t", up, tc.removed)
			}
			if tc.removed != strings.Contains(out.String(), "removed "+name) {
				t.Fatalf("removed=%t but printed %q", tc.removed, out.String())
			}
			if (tc.lease == nil) != strings.Contains(out.String(), "left "+name+": it has no lease") {
				t.Fatalf("lease %v but printed %q", tc.lease, out.String())
			}
			if want := map[bool]int{true: 0, false: 2}[tc.removed]; len(f.volumes) != want {
				t.Fatalf("volumes left: %v, want %d", f.volumes, want)
			}
		})
	}
}

// The daemon is alive in one half and gone in the other: neither may matter.
func TestReapLeavesAnUnreadableLease(t *testing.T) {
	for _, lease := range append(unreadableLeases(os.Getppid()), unreadableLeases(exitedPID(t))...) {
		fakeProc(t)
		f := newFake()
		name := f.addInstanceWithLeaseXML(t, "00000001", lease)
		var out bytes.Buffer
		err := reap(context.Background(), f, &out)
		if err == nil || !strings.Contains(err.Error(), "left "+name+": unreadable lease") || out.Len() > 0 {
			t.Errorf("%s: err=%v printed %q", lease, err, out.String())
		}
		if f.domains[name] == nil || len(f.volumes) != 2 {
			t.Errorf("%s: domains %v, volumes %v", lease, f.domains, f.volumes)
		}
	}
}

func TestReapGoesOnPastOneItCannotJudge(t *testing.T) {
	fakeProc(t)
	f := newFake()
	dead := daemon{PID: exitedPID(t), Start: 100, PIDNS: testPIDNS}
	elsewhere := dead
	elsewhere.PIDNS = "pid:[2]"
	kept := f.addInstance(t, "00000001", &vmLease{Daemon: elsewhere, Pool: "pool", Expires: 1})
	f.addInstance(t, "00000002", &vmLease{Daemon: dead, Pool: "pool", Expires: 1})
	f.domains["broken"] = &fakeDomain{xml: "<domain", running: true}
	err := reap(context.Background(), f, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), kept) || !strings.Contains(err.Error(), "parsing domain XML") {
		t.Fatalf("err=%v", err)
	}
	if len(f.domains) != 2 || f.domains[kept] == nil {
		t.Fatalf("domains left: %v", f.domains)
	}
}

func TestReapReportsFailedRemoval(t *testing.T) {
	fakeProc(t)
	f := newFake()
	name := f.addInstance(t, "00000001", &vmLease{Daemon: daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}, Pool: "pool", Expires: 1})
	f.destroyErr = errors.New("busy")
	var out bytes.Buffer
	if err := reap(context.Background(), f, &out); err == nil || !strings.Contains(err.Error(), name) || out.Len() > 0 {
		t.Fatalf("err=%v printed %q", err, out.String())
	}
}

// Each of these reads decides whether a VM goes, so one that fails must keep it
// and be reported.
func TestReapKeepsTheVMWhenAReadFails(t *testing.T) {
	boom := errors.New("connection reset")
	for want, fault := range map[string]func(*testing.T, *fakeClient){
		"uptime":                 func(t *testing.T, _ *fakeClient) { _ = os.Remove(filepath.Join(procPath, "uptime")) },
		"self/ns/pid":            func(t *testing.T, _ *fakeClient) { _ = os.Remove(filepath.Join(procPath, "self/ns/pid")) },
		"listing active domains": func(_ *testing.T, f *fakeClient) { f.activeErr = boom },
		"rereading the lease":    func(_ *testing.T, f *fakeClient) { f.listDomErr = boom },
	} {
		t.Run(want, func(t *testing.T) {
			fakeProc(t)
			f := newFake()
			name := f.addInstance(t, "00000001", &vmLease{Daemon: daemon{PID: exitedPID(t), Start: 5, PIDNS: testPIDNS}, Pool: "pool", Expires: 1})
			fault(t, f)
			var out bytes.Buffer
			if err := reap(context.Background(), f, &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() > 0 {
				t.Errorf("err=%v printed %q", err, out.String())
			}
			if f.domains[name] == nil || len(f.volumes) != 2 {
				t.Errorf("domains %v, volumes %v", f.domains, f.volumes)
			}
		})
	}
}

// A claim may land, or a dying daemon renew, while the reaper reads.
func TestReapSeesLeaseWrittenDuringTheRead(t *testing.T) {
	dead := daemon{Start: 100, PIDNS: testPIDNS}
	t.Run("claimed just after the read", func(t *testing.T) {
		fakeProc(t)
		dead.PID = exitedPID(t)
		f := newFake()
		name := f.addInstance(t, "00000001", &vmLease{Daemon: dead, Pool: "pool", Expires: testUptime})
		f.afterActiveRead = func() { setUptime(t, testUptime+reapMargin) }
		if err := reap(context.Background(), f, &bytes.Buffer{}); err != nil || f.domains[name] == nil {
			t.Fatalf("err=%v domains=%v: judged by a clock read after the domains", err, f.domains)
		}
	})
	t.Run("renewed just after the read", func(t *testing.T) {
		fakeProc(t)
		dead.PID = exitedPID(t)
		f := newFake()
		name := f.addInstance(t, "00000001", &vmLease{Daemon: dead, Pool: "pool", Expires: 1})
		f.afterActiveRead = func() {
			b, _ := xml.Marshal(vmLease{Daemon: dead, Pool: "pool", Expires: testUptime + 600})
			if err := f.SetLease(context.Background(), name, string(b)); err != nil {
				t.Error(err)
			}
		}
		if err := reap(context.Background(), f, &bytes.Buffer{}); err != nil || f.domains[name] == nil {
			t.Fatalf("err=%v domains=%v: removed on a lease that had been renewed", err, f.domains)
		}
	})
}

// The daemon here is a real child process. Without a real /proc its entry is
// written by hand, and only its exit is asked of the kernel.
func TestReapWaitsForRealDaemonToExit(t *testing.T) {
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	if runtime.GOOS != "linux" {
		fakeProc(t)
		writeStat(t, child.Process.Pid, "S", 100)
	}
	d, err := findDaemon(child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	f := newFake()
	name := f.addInstance(t, "00000001", &vmLease{Daemon: d, Pool: "pool", Expires: -reapMargin})
	if err := reap(context.Background(), f, &bytes.Buffer{}); err != nil || f.domains[name] == nil {
		t.Fatalf("daemon alive: err=%v domains=%v", err, f.domains)
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	if runtime.GOOS != "linux" {
		_ = os.RemoveAll(filepath.Join(procPath, strconv.Itoa(child.Process.Pid)))
	}
	if err := reap(context.Background(), f, &bytes.Buffer{}); err != nil || f.domains[name] != nil {
		t.Fatalf("daemon killed: err=%v domains=%v", err, f.domains)
	}
}

func TestReapArguments(t *testing.T) {
	for want, args := range map[string][]string{
		"local unix socket":   {"-uri", "qemu+ssh://host/system"},
		"unexpected argument": {"qemu:///session"},
	} {
		if err := Reap(context.Background(), args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err=%v, want %q", args, err, want)
		}
	}
}
