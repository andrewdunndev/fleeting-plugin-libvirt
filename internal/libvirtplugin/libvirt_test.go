package libvirtplugin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
)

// fakeLinks stands in for libvirt: each dial returns a new connection, and
// it records which connections are in use and which were hung up.
type fakeLinks struct {
	mu     sync.Mutex
	dials  int
	inUse  map[*libvirt.Libvirt]int
	hungUp map[*libvirt.Libvirt]int
	alive  bool
	// cutOff counts hangups of a connection with a call still on it.
	cutOff int
}

func newFakeClient() (*libvirtClient, *fakeLinks) {
	f := &fakeLinks{inUse: map[*libvirt.Libvirt]int{}, hungUp: map[*libvirt.Libvirt]int{}, alive: true}
	c := &libvirtClient{
		uri: &url.URL{Scheme: "test"},
		dial: func(*url.URL) (*libvirt.Libvirt, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.dials++
			return &libvirt.Libvirt{}, nil
		},
		live: func(*libvirt.Libvirt) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.alive
		},
		hangup: func(l *libvirt.Libvirt) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.hungUp[l]++
			if f.inUse[l] > 0 {
				f.cutOff++
			}
			return nil
		},
	}
	return c, f
}

// use runs one operation that ends with err, and fails if it was handed no
// connection or one already hung up.
func (f *fakeLinks) use(t *testing.T, c *libvirtClient, err error) *libvirt.Libvirt {
	t.Helper()
	l, done, cerr := c.conn(context.Background())
	if cerr != nil {
		t.Error(cerr)
		return nil
	}
	f.mu.Lock()
	if l == nil || f.hungUp[l] > 0 {
		t.Errorf("handed connection %p, hung up %d times", l, f.hungUp[l])
	}
	f.inUse[l]++
	f.mu.Unlock()
	runtime.Gosched()
	f.mu.Lock()
	f.inUse[l]--
	f.mu.Unlock()
	done(&err)
	return l
}

var errClosed = libvirt.Error{Code: uint32(libvirt.ErrInternalError), Message: "internal error: client socket is closed"}

func TestConnRedialsDroppedConnection(t *testing.T) {
	c, f := newFakeClient()
	a := f.use(t, c, nil)
	if b := f.use(t, c, nil); b != a || f.dials != 1 {
		t.Fatalf("dials=%d with a live connection, want 1", f.dials)
	}
	f.alive = false
	f.use(t, c, nil)
	if f.dials != 2 {
		t.Fatalf("dials=%d after the connection dropped, want 2", f.dials)
	}
}

func TestClosedErrorRedialsAndHangsUpOnce(t *testing.T) {
	c, f := newFakeClient()
	a := f.use(t, c, nil)
	f.use(t, c, fmt.Errorf("listing volumes: %w", errClosed))
	b := f.use(t, c, nil)
	if b == a || f.dials != 2 || f.hungUp[a] != 1 {
		t.Fatalf("dials=%d hangups of the closed connection=%d, want 2 and 1", f.dials, f.hungUp[a])
	}
	f.use(t, c, libvirt.Error{Message: "domain not found"})
	if f.dials != 2 {
		t.Fatalf("dials=%d after an ordinary error, want 2", f.dials)
	}
	f.use(t, c, libvirt.ErrInterrupted)
	if f.use(t, c, nil) == b || f.dials != 3 {
		t.Fatalf("dials=%d after an interrupted call, want 3", f.dials)
	}
}

func TestCloseLeavesACallInFlightItsConnection(t *testing.T) {
	c, f := newFakeClient()
	l, done, err := c.conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil || f.hungUp[l] != 0 {
		t.Fatalf("close: err=%v hangups=%d with a call in flight, want none", err, f.hungUp[l])
	}
	var none error
	done(&none)
	if f.hungUp[l] != 1 {
		t.Fatalf("hangups=%d after the last call left, want 1", f.hungUp[l])
	}
}

// warnings counts the warnings logged to it.
type warnings struct {
	hclog.Logger
	n atomic.Int32
}

func (w *warnings) Warn(string, ...any) { w.n.Add(1) }

func TestOutageLogsOneWarning(t *testing.T) {
	c, f := newFakeClient()
	w := &warnings{Logger: hclog.NewNullLogger()}
	c.log = w
	f.use(t, c, errClosed)
	f.use(t, c, errClosed)
	f.alive = false
	f.use(t, c, errClosed)
	if w.n.Load() != 1 {
		t.Fatalf("warnings=%d over one outage, want 1", w.n.Load())
	}
	f.alive = true
	f.use(t, c, nil)
	f.use(t, c, errClosed)
	if w.n.Load() != 2 {
		t.Fatalf("warnings=%d over two outages, want 2", w.n.Load())
	}
}

func TestStaleClosedErrorKeepsCurrentConnection(t *testing.T) {
	c, f := newFakeClient()
	l, doneA, err := c.conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f.use(t, c, errClosed)
	b := f.use(t, c, nil)
	if f.hungUp[l] != 0 {
		t.Fatal("hung up a connection with a call still in flight")
	}
	closed := error(errClosed)
	doneA(&closed)
	if f.hungUp[l] != 1 {
		t.Fatalf("hangups=%d after the last call left, want 1", f.hungUp[l])
	}
	if f.use(t, c, nil) != b || f.dials != 2 {
		t.Fatalf("dials=%d: a closed error from a replaced connection retired its successor", f.dials)
	}
}

// TestConnSwapUnderConcurrentClosedErrors runs operations from many
// goroutines while some fail as closed; run it with -race.
func TestConnSwapUnderConcurrentClosedErrors(t *testing.T) {
	c, f := newFakeClient()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 200 {
				var err error
				if (g+i)%7 == 0 {
					err = errClosed
				}
				f.use(t, c, err)
			}
		})
	}
	wg.Wait()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cutOff > 0 {
		t.Fatalf("%d hangups cut off a call in flight", f.cutOff)
	}
	if len(f.hungUp) != f.dials {
		t.Fatalf("hung up %d of %d connections", len(f.hungUp), f.dials)
	}
	for l, n := range f.hungUp {
		if n != 1 {
			t.Fatalf("connection %p hung up %d times", l, n)
		}
	}
}

func TestAddressesOfMACIgnoresOtherInterfaces(t *testing.T) {
	ifaces := []libvirt.DomainInterface{
		{Name: "docker0", Hwaddr: libvirt.OptString{"02:42:aa:bb:cc:dd"}, Addrs: []libvirt.DomainIPAddr{{Addr: "172.17.0.1"}}},
		{Name: "lo", Addrs: []libvirt.DomainIPAddr{{Addr: "127.0.0.1"}}},
		{Name: "enp1s0", Hwaddr: libvirt.OptString{"52:54:00:AB:CD:EF"}, Addrs: []libvirt.DomainIPAddr{{Addr: "fe80::1"}, {Addr: "192.168.122.9"}}},
	}
	got := addressesOfMAC(ifaces, "52:54:00:ab:cd:ef")
	if !slices.Equal(got, []string{"fe80::1", "192.168.122.9"}) {
		t.Fatalf("got %v", got)
	}
	if pickAddress(got) != "192.168.122.9" {
		t.Fatalf("picked %q", pickAddress(got))
	}
	if got := addressesOfMAC(ifaces, ""); len(got) != 0 {
		t.Fatalf("empty MAC matched %v", got)
	}
}

func TestResidentOfReadsRSSAndLeavesOutDomainsWithoutIt(t *testing.T) {
	param := func(field string, kib uint64) libvirt.TypedParam {
		return libvirt.TypedParam{Field: field, Value: libvirt.TypedParamValue{D: 4, I: kib}}
	}
	got := residentOf([]libvirt.DomainStatsRecord{
		{Dom: libvirt.Domain{Name: "a"}, Params: []libvirt.TypedParam{param("balloon.current", 4096), param("balloon.rss", 1024)}},
		{Dom: libvirt.Domain{Name: "b"}, Params: []libvirt.TypedParam{param("balloon.current", 4096)}},
	})
	if want := map[string]uint64{"a": 1024}; !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestURIPasswordNeverReachesErrors(t *testing.T) {
	const pw = "hunter2secret"
	u, err := url.Parse("qemu+tcp://admin:" + pw + "@host/system")
	if err != nil {
		t.Fatal(err)
	}
	c := &libvirtClient{
		uri:  u,
		dial: func(*url.URL) (*libvirt.Libvirt, error) { return nil, errors.New("refused " + u.String()) },
		live: func(*libvirt.Libvirt) bool { return false },
	}
	if _, _, err := c.conn(context.Background()); err == nil || strings.Contains(err.Error(), pw) {
		t.Errorf("conn error = %v, want one without the password", err)
	}
	if _, err := dialLibvirt("qemu+tcp://admin:" + pw + "@ho st:%zz/system"); err == nil || strings.Contains(err.Error(), pw) {
		t.Errorf("dialLibvirt error = %v, want one without the password", err)
	}
}
