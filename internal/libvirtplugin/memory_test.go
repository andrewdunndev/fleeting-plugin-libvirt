package libvirtplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// addDomain starts a domain the plugin did not make. An empty partition is
// left out of the XML.
func (f *fakeClient) addDomain(name, partition string, mib int) {
	var resource string
	if partition != "" {
		resource = "<resource><partition>" + partition + "</partition></resource>"
	}
	f.domains[name] = &fakeDomain{running: true, xml: fmt.Sprintf(
		"<domain type='kvm'><name>%s</name><memory unit='KiB'>%d</memory>%s</domain>", name, mib<<10, resource)}
}

// budgetConfig is an entry whose instances are each charged 5120 MiB.
func budgetConfig(t *testing.T, partition string, budget map[string]int) Config {
	t.Helper()
	c := baseConfig()
	c.ResourcePartition = partition
	c.LockFile = filepath.Join(t.TempDir(), "lock")
	c.MemoryBudgetMiB = budget
	return c
}

func writeMeminfo(t testing.TB, body string) {
	t.Helper()
	old := meminfoPath
	meminfoPath = filepath.Join(t.TempDir(), "meminfo")
	t.Cleanup(func() { meminfoPath = old })
	if err := os.WriteFile(meminfoPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryBudgetCountsPartitions(t *testing.T) {
	const ci, forks = "/machine/ci", "/machine/ci/forks"
	type vm struct {
		name, partition string
		mib             int
	}
	tests := []struct {
		name      string
		partition string
		budget    map[string]int
		running   []vm
		// refusedBy is the partition the refusal names, empty when admitted.
		refusedBy string
	}{
		{"idle host, exact fit", ci, map[string]int{ci: 5120}, nil, ""},
		{"foreign VM and its overhead fit exactly", ci, map[string]int{ci: 8192}, []vm{{"script-1", ci, 2048}}, ""},
		{"foreign VM's overhead is over", ci, map[string]int{ci: 8191}, []vm{{"script-1", ci, 2048}}, ci},
		{"VM below is charged above", ci, map[string]int{ci: 8191}, []vm{{"x", forks, 2048}}, ci},
		{"VM above is not charged below", forks, map[string]int{ci: 65536, forks: 5120}, []vm{{"x", ci, 2048}}, ""},
		{"nested entry held by the outer budget", forks, map[string]int{ci: 8191, forks: 65536}, []vm{{"x", ci, 2048}}, ci},
		{"nested entry held by its own budget", forks, map[string]int{ci: 65536, forks: 8191}, []vm{{"x", forks, 2048}}, forks},
		{"sibling is not charged", ci, map[string]int{ci: 5120}, []vm{{"x", "/machine/lab", 2048}}, ""},
		{"sibling sharing a string prefix is not charged", ci, map[string]int{ci: 5120}, []vm{{"x", "/machine/cinema", 2048}}, ""},
		{"trailing slash is the same partition", ci + "/", map[string]int{ci: 8191}, []vm{{"x", ci + "/", 2048}}, ci},
		{"no partition is /machine", "", map[string]int{"/machine": 8191}, []vm{{"x", "", 2048}}, "/machine"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g, f := newGroup(t, budgetConfig(t, tc.partition, tc.budget), false)
			for _, v := range tc.running {
				f.addDomain(v.name, v.partition, v.mib)
			}
			n, err := g.Increase(context.Background(), 1)
			if tc.refusedBy == "" {
				if n != 1 || err != nil {
					t.Fatalf("n=%d err=%v, want admitted", n, err)
				}
				return
			}
			if n != 0 || !errors.Is(err, errAdmissionRefused) || !strings.HasPrefix(err.Error(), "admission refused for job-") ||
				!strings.Contains(err.Error(), ": "+tc.refusedBy+" has ") {
				t.Fatalf("n=%d err=%v, want a refusal by %s", n, err, tc.refusedBy)
			}
			if len(f.createdVolumes) != 0 {
				t.Fatalf("refused create made %v", f.createdVolumes)
			}
		})
	}
}

func TestMemoryBudgetCountsOwnInstancesAcrossRestart(t *testing.T) {
	c := budgetConfig(t, "/machine/ci", map[string]int{"/machine/ci": 2 * 5120})
	g, f := newGroup(t, c, false)
	if n, err := g.Increase(context.Background(), 3); n != 2 || err != nil {
		t.Fatalf("n=%d err=%v, want 2 and nil", n, err)
	}
	again := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
	if _, err := again.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
	if n, err := again.Increase(context.Background(), 1); n != 0 || !errors.Is(err, errNoMemory) {
		t.Fatalf("after a restart: n=%d err=%v", n, err)
	}
}

func TestMemoryBudgetHoldsAcrossPluginsSharingALock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := budgetConfig(t, "/machine/ci", map[string]int{"/machine/ci": 5120})
		a, f := newGroup(t, c, false)
		f.createDelay = 150 * time.Millisecond
		c.NamePrefix = "other-"
		b := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
		if _, err := b.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, g := range []*InstanceGroup{a, b} {
			wg.Go(func() { _, _ = g.Increase(context.Background(), 1) })
		}
		wg.Wait()
		if len(f.domains) != 1 {
			t.Fatalf("%d domains started, want 1", len(f.domains))
		}
	})
}

func TestReservedHostMemory(t *testing.T) {
	// One instance needs 4096 MiB besides the 1024 MiB reserve.
	tests := []struct {
		name      string
		available int
		resident  map[string]uint64
		admitted  bool
	}{
		{"all touched, exact fit", 5120, map[string]uint64{"lab": 2048 << 10}, true},
		{"all touched, one short", 5119, map[string]uint64{"lab": 2048 << 10}, false},
		{"untouched memory is spoken for", 5120, map[string]uint64{"lab": 2047 << 10}, false},
		{"partly touched, exact fit", 6144, map[string]uint64{"lab": 1024 << 10}, true},
		{"unknown resident size is all untouched", 7167, nil, false},
		{"unknown resident size, exact fit", 7168, nil, true},
		{"resident above guest memory adds nothing", 5119, map[string]uint64{"lab": 4096 << 10}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeMeminfo(t, fmt.Sprintf("MemTotal: 99999999 kB\nMemFree: 1 kB\nMemAvailable:   %d kB\n", tc.available<<10))
			c := budgetConfig(t, "/machine/ci", nil)
			c.ReservedHostMemoryMiB = 1024
			g, f := newGroup(t, c, false)
			f.addDomain("lab", "/machine/lab", 2048)
			f.resident = tc.resident
			n, err := g.Increase(context.Background(), 1)
			if tc.admitted && (n != 1 || err != nil) {
				t.Fatalf("n=%d err=%v, want admitted", n, err)
			}
			if !tc.admitted && (n != 0 || !errors.Is(err, errNoMemory) || !strings.HasPrefix(err.Error(), "admission refused for job-")) {
				t.Fatalf("n=%d err=%v, want a refusal", n, err)
			}
		})
	}
}

func TestUnreadableMemoryFailsCreateWithoutARefusal(t *testing.T) {
	tests := []struct {
		name    string
		meminfo string
		fault   func(*fakeClient)
		want    string
	}{
		{"domains", "MemAvailable: 99999999 kB\n", func(f *fakeClient) { f.activeErr = errors.New("boom") }, "boom"},
		{"resident", "MemAvailable: 99999999 kB\n", func(f *fakeClient) { f.residentErr = errors.New("boom") }, "boom"},
		{"domain without memory", "MemAvailable: 99999999 kB\n", func(f *fakeClient) {
			f.domains["x"] = &fakeDomain{running: true, xml: "<domain><name>x</name></domain>"}
		}, `domain "x"`},
		{"domain memory in another unit", "MemAvailable: 99999999 kB\n", func(f *fakeClient) {
			f.domains["x"] = &fakeDomain{running: true, xml: "<domain><name>x</name><memory unit='GiB'>1</memory></domain>"}
		}, `domain "x"`},
		{"domain with empty memory", "MemAvailable: 99999999 kB\n", func(f *fakeClient) {
			f.domains["x"] = &fakeDomain{running: true, xml: "<domain><name>x</name><memory unit='KiB'/></domain>"}
		}, `domain "x"`},
		{"meminfo", "MemFree: 99999999 kB\n", func(*fakeClient) {}, "MemAvailable"},
		{"meminfo missing", "", func(*fakeClient) { _ = os.Remove(meminfoPath) }, "no such file"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeMeminfo(t, tc.meminfo)
			c := budgetConfig(t, "/machine/ci", map[string]int{"/machine/ci": 65536})
			c.ReservedHostMemoryMiB = 1
			g, f := newGroup(t, c, false)
			tc.fault(f)
			n, err := g.Increase(context.Background(), 1)
			if n != 0 || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "refused") {
				t.Fatalf("n=%d err=%v, want a fault naming %q", n, err, tc.want)
			}
			if len(f.createdVolumes) != 0 || g.held != nil {
				t.Fatalf("volumes=%v held=%v", f.createdVolumes, g.held)
			}
		})
	}
}

func TestLargestMemoryIsNotReadAsZero(t *testing.T) {
	d, err := parseDomainMemory("<domain><name>x</name><memory unit='KiB'>18446744073709551615</memory></domain>")
	if err != nil || d.MemoryMiB != 1<<54 {
		t.Fatalf("read %d MiB, %v", d.MemoryMiB, err)
	}
}

func TestMemoryRefusalHoldsFlat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		productionBackoff(t)
		g, f := newGroup(t, budgetConfig(t, "/machine/ci", map[string]int{"/machine/ci": 5120}), false)
		f.addDomain("x", "/machine/ci", 2048)
		for i := range 3 {
			if _, err := g.Increase(context.Background(), 1); !errors.Is(err, errNoMemory) || strings.Contains(err.Error(), "held for") {
				t.Fatalf("refusal %d: %v", i, err)
			}
			if got := time.Until(g.holdUntil); got != refusalBackoff {
				t.Fatalf("window %d = %v, want %v", i, got, refusalBackoff)
			}
			if _, err := g.Increase(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "held for") {
				t.Fatalf("not held: %v", err)
			}
			time.Sleep(refusalBackoff)
		}
		g.holdRefusals(errAdmissionRefused)
		if got := time.Until(g.holdUntil); got != refusalBackoff {
			t.Fatalf("memory refusals lengthened the next hold to %v", got)
		}
	})
}

func TestAdmitCommandRunsOnlyOnceMemoryFits(t *testing.T) {
	c := budgetConfig(t, "/machine/ci", map[string]int{"/machine/ci": 5120})
	ran := filepath.Join(t.TempDir(), "ran")
	c.AdmitCommand = "touch " + ran + "; false"
	g, f := newGroup(t, c, false)
	f.addDomain("x", "/machine/ci", 2048)
	if _, err := g.Increase(context.Background(), 1); !errors.Is(err, errNoMemory) {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("admit_command ran for an instance that does not fit")
	}
	delete(f.domains, "x")
	if _, err := g.Increase(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "admit_command") {
		t.Fatalf("admit_command did not decide: %v", err)
	}
}

func TestMemoryKeysDecodeAndDefault(t *testing.T) {
	raw := `{"pool_name":"p","base_volume_name":"b","name_prefix":"job-","firmware":"bios","lock_file":"/run/lock",
		"memory_budget_mib":{"/machine":8192},"reserved_host_memory_mib":2048}`
	g := &InstanceGroup{connect: func(string) (Client, error) { return newFake(), nil }}
	if err := json.Unmarshal([]byte(raw), g); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
	if g.MemoryBudgetMiB["/machine"] != 8192 || g.MemoryOverheadMiB != 1024 || g.ReservedHostMemoryMiB != 2048 {
		t.Fatalf("%+v", g.Config)
	}
}
