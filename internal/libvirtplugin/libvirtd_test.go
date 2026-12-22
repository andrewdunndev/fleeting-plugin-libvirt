package libvirtplugin

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
)

// testDaemon is a private libvirtd listening in its own directory.
type testDaemon struct {
	sock        string
	kill, start func()
}

func startLibvirtd(t *testing.T, bin string) testDaemon {
	t.Helper()
	dir := t.TempDir()
	conf := filepath.Join(dir, "libvirtd.conf")
	if err := os.WriteFile(conf, fmt.Appendf(nil, "unix_sock_dir = %q\nauth_unix_rw = \"none\"\n", dir), 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "libvirt-sock")
	daemonLog, err := os.Create(filepath.Join(dir, "libvirtd.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := os.ReadFile(daemonLog.Name())
			t.Logf("libvirtd output:\n%s", out)
		}
	})

	var daemon *exec.Cmd
	start := func() {
		t.Helper()
		daemon = exec.Command(bin, "-f", conf, "-p", filepath.Join(dir, "libvirtd.pid"))
		daemon.Stdout, daemon.Stderr = daemonLog, daemonLog
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if conn, err := net.Dial("unix", sock); err == nil {
				_ = conn.Close()
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("libvirtd did not open its socket within 30s")
			}
		}
	}
	kill := func() {
		_ = daemon.Process.Kill()
		_ = daemon.Wait()
	}
	start()
	t.Cleanup(kill)
	return testDaemon{sock: sock, kill: kill, start: start}
}

// TestRedialAcrossLibvirtdRestart runs two private libvirtds, the first
// proxying to the test driver of the second, and kills each under concurrent
// calls. Killing the second leaves the client's socket open while its calls
// fail as closed; killing the first drops the socket. Every caller must recover
// once the daemon is back, with one redial and one warning per outage, and
// Close must leave no connection goroutines behind. It skips unless
// FLEETING_LIBVIRT_LIBVIRTD names a libvirtd binary.
func TestRedialAcrossLibvirtdRestart(t *testing.T) {
	bin := os.Getenv("FLEETING_LIBVIRT_LIBVIRTD")
	if bin == "" {
		t.Skip("FLEETING_LIBVIRT_LIBVIRTD is not set")
	}
	backend := startLibvirtd(t, bin)
	// libvirtd refuses a client's URI that names a transport, but opens its own
	// default when the client names none, so the proxy reaches the backend that
	// way.
	t.Setenv("LIBVIRT_DEFAULT_URI", "test+unix:///default?socket="+url.QueryEscape(backend.sock))
	proxy := startLibvirtd(t, bin)

	base := runtime.NumGoroutine()
	cl, err := dialLibvirt("?socket=" + url.QueryEscape(proxy.sock))
	if err != nil {
		t.Fatal(err)
	}
	c := cl.(*libvirtClient)
	w := &warnings{Logger: hclog.NewNullLogger()}
	c.log = w
	var dials atomic.Int32
	dials.Store(1)
	dial := c.dial
	c.dial = func(u *url.URL) (*libvirt.Libvirt, error) {
		l, err := dial(u)
		if err == nil {
			dials.Add(1)
		}
		return l, err
	}

	ctx, stop := context.WithCancel(context.Background())
	const workers, outages = 8, 2
	var ok [workers]atomic.Int64
	var seen sync.Map
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				var err error
				if w%2 == 0 {
					var doms []DomainInfo
					doms, err = c.ListDomains(ctx, "")
					if err == nil && len(doms) == 0 {
						err = fmt.Errorf("the test driver listed no domains")
					}
				} else {
					_, err = c.LibVersion(ctx)
				}
				if err == nil {
					ok[w].Store(time.Now().UnixNano())
				} else if _, dup := seen.LoadOrStore(err.Error(), true); !dup && ctx.Err() == nil {
					t.Logf("worker %d: %v", w, err)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}

	restart := func(d testDaemon) {
		t.Helper()
		d.kill()
		time.Sleep(500 * time.Millisecond)
		d.start()
		back := time.Now().UnixNano()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			n := 0
			for w := range workers {
				if ok[w].Load() > back {
					n++
				}
			}
			if n == workers {
				return
			}
			if time.Now().After(deadline) {
				stop()
				wg.Wait()
				t.Fatalf("%d of %d workers recovered within 30s of the restart", n, workers)
			}
		}
	}

	// Hold the connection from before the first outage: losing the backend
	// must leave it open yet failing as closed, which a liveness check cannot
	// see.
	old, done, err := c.conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restart(backend)
	_, _, err = old.ConnectListAllDomains(1, 0)
	if !old.IsConnected() || err == nil || !strings.Contains(err.Error(), "client socket is closed") {
		t.Errorf("connection from before the backend restart: connected=%t err=%v, want it open and failing as closed", old.IsConnected(), err)
	}
	var none error
	done(&none)
	restart(proxy)
	stop()
	wg.Wait()

	if got := dials.Load(); got != 1+outages {
		t.Errorf("connected %d times over %d outages, want %d", got, outages, 1+outages)
	}
	if got := w.n.Load(); got != outages {
		t.Errorf("logged %d warnings over %d outages, want %d", got, outages, outages)
	}
	if err := c.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); runtime.NumGoroutine() > base; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines after Close, %d before the dial:\n%s", runtime.NumGoroutine(), base, buf[:runtime.Stack(buf, true)])
		}
	}
}

// TestSetLeaseOnLibvirt writes a lease through the test driver of a private
// libvirtd and reads it back: replaced, not added to, beside the ownership
// element, and removed. It skips unless FLEETING_LIBVIRT_LIBVIRTD names a
// libvirtd binary.
func TestSetLeaseOnLibvirt(t *testing.T) {
	bin := os.Getenv("FLEETING_LIBVIRT_LIBVIRTD")
	if bin == "" {
		t.Skip("FLEETING_LIBVIRT_LIBVIRTD is not set")
	}
	c, err := dialLibvirt("test:///default?socket=" + url.QueryEscape(startLibvirtd(t, bin).sock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	element := func(expires int64) string {
		b, err := xml.Marshal(vmLease{Daemon: daemon{PID: 7, Start: 8, PIDNS: testPIDNS}, Pool: "pool", Expires: expires})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	meta, err := xml.Marshal(instanceMeta{Prefix: "job-"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.CreateDomain(ctx, "<domain type='test'><name>job-a</name><memory>8192</memory><os><type>hvm</type></os><metadata>"+
		string(meta)+element(1)+"</metadata></domain>"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{1, 2, 3, 0} {
		if want > 1 {
			err = c.SetLease(ctx, "job-a", element(want))
		} else if want == 0 {
			err = c.SetLease(ctx, "job-a", "")
		}
		if err != nil {
			t.Fatalf("lease %d: %v", want, err)
		}
		doms, err := c.ListDomains(ctx, "job-a")
		if err != nil || len(doms) != 1 || doms[0].Prefix != "job-" {
			t.Fatalf("lease %d: got %+v %v", want, doms, err)
		}
		if l := doms[0].Lease; want == 0 && l != nil || want > 0 && (l == nil || l.Expires != want || l.Daemon != daemon{PID: 7, Start: 8, PIDNS: testPIDNS}) {
			t.Fatalf("lease %d read back as %+v", want, l)
		}
	}
	if err := c.SetLease(ctx, "job-gone", element(1)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing domain: %v", err)
	}
}
