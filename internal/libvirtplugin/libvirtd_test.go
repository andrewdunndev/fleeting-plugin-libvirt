package libvirtplugin

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
)

// TestRedialAcrossLibvirtdRestart runs a private libvirtd and kills it twice
// under concurrent calls through its test driver. Every caller must recover
// once the daemon is back, with one redial and one warning per outage, and
// Close must leave no connection goroutines behind. It skips unless
// FLEETING_LIBVIRT_LIBVIRTD names a libvirtd binary.
func TestRedialAcrossLibvirtdRestart(t *testing.T) {
	bin := os.Getenv("FLEETING_LIBVIRT_LIBVIRTD")
	if bin == "" {
		t.Skip("FLEETING_LIBVIRT_LIBVIRTD is not set")
	}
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

	base := runtime.NumGoroutine()
	cl, err := dialLibvirt("test:///default?socket=" + url.QueryEscape(sock))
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
	const workers = 8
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

	const outages = 2
	for range outages {
		kill()
		time.Sleep(500 * time.Millisecond)
		start()
		back := time.Now().UnixNano()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			n := 0
			for w := range workers {
				if ok[w].Load() > back {
					n++
				}
			}
			if n == workers {
				break
			}
			if time.Now().After(deadline) {
				stop()
				wg.Wait()
				t.Fatalf("%d of %d workers recovered within 30s of the restart", n, workers)
			}
		}
	}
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
