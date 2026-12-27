package libvirtplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/crypto/ssh"
)

func baseConfig() Config {
	return Config{
		PoolName: "pool", BaseVolumeName: "golden", NamePrefix: "job-", MaxSize: 4,
		Title: "ci", NetworkName: "runner", ResourcePartition: "/machine/ci", Firmware: "bios",
	}
}

func newGroup(t *testing.T, c Config, static bool) (*InstanceGroup, *fakeClient) {
	t.Helper()
	f := newFake()
	g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: "root", UseStaticCredentials: static},
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	return g, f
}

// openPort makes every guest's SSH port accept connections.
func openPort(t *testing.T) {
	t.Helper()
	orig := dialContext
	dialContext = func(context.Context, string, string) (net.Conn, error) {
		c, s := net.Pipe()
		_ = s.Close()
		return c, nil
	}
	t.Cleanup(func() { dialContext = orig })
}

func states(t *testing.T, g *InstanceGroup) map[string]provider.State {
	t.Helper()
	out := map[string]provider.State{}
	if err := g.Update(context.Background(), func(i string, s provider.State) { out[i] = s }); err != nil {
		t.Fatal(err)
	}
	return out
}

// ledgerGroup builds a group whose admit_command admits while fewer than
// slots files sit in a directory the fake fills as domains start.
func ledgerGroup(t *testing.T, slots int) (*InstanceGroup, *fakeClient, string) {
	t.Helper()
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger")
	if err := os.Mkdir(ledger, 0o755); err != nil {
		t.Fatal(err)
	}
	c := baseConfig()
	c.LockFile = filepath.Join(dir, "lock")
	c.AdmitCommand = fmt.Sprintf(`[ "$(ls %s | wc -l)" -lt %d ]`, ledger, slots)
	g, f := newGroup(t, c, false)
	f.onDomainCreated = func(name string) {
		_ = os.WriteFile(filepath.Join(ledger, name), nil, 0o600)
	}
	return g, f, ledger
}

func TestConcurrentIncreasesAdmitOneAgainstOneSlotLedger(t *testing.T) {
	g, f, _ := ledgerGroup(t, 1)
	f.createDelay = 150 * time.Millisecond
	var wg sync.WaitGroup
	got := make([]int, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = g.Increase(context.Background(), 1)
		}()
	}
	wg.Wait()
	if got[0]+got[1] != 1 {
		t.Fatalf("admitted %v, want exactly one", got)
	}
	if len(f.domains) != 1 {
		t.Fatalf("%d domains started", len(f.domains))
	}
}

func TestAdmissionRefusalIsPartialIncreaseAndLeaksNothing(t *testing.T) {
	g, f, _ := ledgerGroup(t, 2)
	n, err := g.Increase(context.Background(), 3)
	if n != 2 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.domains) != 2 || len(f.volumes) != 2 {
		t.Fatalf("domains=%d volumes=%d", len(f.domains), len(f.volumes))
	}
}

func TestLockFileAloneAllowedAndAdmitNeedsLock(t *testing.T) {
	c := baseConfig()
	c.LockFile = filepath.Join(t.TempDir(), "lock")
	g, f := newGroup(t, c, false)
	if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.domains) != 1 {
		t.Fatal("no domain")
	}
	c = baseConfig()
	c.AdmitCommand = "true"
	if err := c.normalize(); err == nil || !strings.Contains(err.Error(), "lock_file") {
		t.Fatalf("admit_command without lock_file accepted: %v", err)
	}
}

func TestAdmitCommandSeesInstanceEnv(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	c := baseConfig()
	c.LockFile = filepath.Join(dir, "lock")
	c.MemoryMiB = 2048
	c.AdmitCommand = fmt.Sprintf(`echo "$FLEETING_LIBVIRT_NAME $FLEETING_LIBVIRT_MEMORY_MIB" > %s`, out)
	g, f := newGroup(t, c, false)
	if n, _ := g.Increase(context.Background(), 1); n != 1 {
		t.Fatal("not created")
	}
	b, _ := os.ReadFile(out)
	var name string
	for n := range f.domains {
		name = n
	}
	if strings.TrimSpace(string(b)) != name+" 2048" {
		t.Fatalf("env = %q, want %q", b, name+" 2048")
	}
}

func TestUpdateDeletesOrphanVolumeAndNeverReportsIt(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	orphan := "job-" + prefixTag("job-") + "-deadbeef"
	f.volumes[orphan] = "<volume/>"
	f.volumes["job-other-volume"] = "<volume/>"
	f.volumes["unrelated"] = "<volume/>"
	if got := states(t, g); len(got) != 0 {
		t.Fatalf("Update = %v", got)
	}
	if _, ok := f.volumes[orphan]; ok {
		t.Fatal("orphan survived")
	}
	if len(f.volumes) != 2 || len(f.deletedVolumes) != 1 {
		t.Fatalf("foreign volumes touched: %v %v", f.volumes, f.deletedVolumes)
	}
}

func TestUpdateKeepsVolumeOfLiveDomainAndInflightCreate(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	name, _ := g.newName()
	g.track(name)
	f.volumes[name] = "<volume/>"
	if got := states(t, g); len(got) != 1 {
		t.Fatalf("Update = %v", got)
	}
	if _, ok := f.volumes[name]; !ok || len(f.deletedVolumes) != 0 || len(f.volumes) != 2 {
		t.Fatalf("volumes %v deleted %v", f.volumes, f.deletedVolumes)
	}
	g.untrack(name)
	states(t, g)
	if _, ok := f.volumes[name]; ok {
		t.Fatal("settled orphan survived")
	}
}

func TestFailedStartLeavesNoVolume(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	f.createErr = errors.New("no VF free")
	n, err := g.Increase(context.Background(), 1)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "no VF free") {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.volumes) != 0 || len(f.domains) != 0 {
		t.Fatalf("leaked volumes=%v domains=%d", f.volumes, len(f.domains))
	}
}

func TestFailedVolumeCreateStartsNothing(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	f.volErr = errors.New("pool full")
	if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.domains) != 0 {
		t.Fatal("domain started without a disk")
	}
}

// A failed create reaches the user as a line in the runner's log, so the line
// itself has to say what to do.
func TestCreateErrorsSayWhatToDo(t *testing.T) {
	noDir := baseConfig()
	noDir.LockFile = filepath.Join(t.TempDir(), "missing", "lock")
	boom := errors.New("boom")
	for want, tc := range map[string]struct {
		config Config
		fail   func(*fakeClient)
	}{
		"its directory must exist":    {noDir, func(*fakeClient) {}},
		`check that pool "pool"`:      {baseConfig(), func(f *fakeClient) { f.volErr = boom }},
		`check that network "runner"`: {baseConfig(), func(f *fakeClient) { f.createErr = boom }},
	} {
		g, f := newGroup(t, tc.config, false)
		tc.fail(f)
		if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Increase = %d, %v, want an error with %q", n, err, want)
		}
	}
	if !strings.Contains(errLockTimedOut.Error(), "lslocks") || !strings.Contains(errNoDevice.Error(), "lower max_instances") {
		t.Errorf("no next step in %q or %q", errLockTimedOut, errNoDevice)
	}
}

// A session URI does not reach the user's own libvirt without a socket, so no
// URI error may offer one.
func TestURIErrorsDoNotOfferSession(t *testing.T) {
	for _, uri := range []string{"qemu+ssh://host/system", "qemu://["} {
		if err := checkLocalURI(uri); err == nil || strings.Contains(err.Error(), "qemu:///session") {
			t.Errorf("checkLocalURI(%q) = %v, want an error without qemu:///session", uri, err)
		}
	}
}

func TestIncreaseWritesIdentityAndSizing(t *testing.T) {
	c := baseConfig()
	c.DiskSizeGiB = 40
	c.VCPUCount, c.MemoryMiB = 4, 8192
	g, f := newGroup(t, c, false)
	if n, _ := g.Increase(context.Background(), 1); n != 1 {
		t.Fatal("not created")
	}
	for name, d := range f.domains {
		for _, want := range []string{
			"<title>ci</title>", "<partition>/machine/ci</partition>", `<source network="runner">`,
			"<prefix>job-</prefix>", "<vcpu>4</vcpu>", `unit="MiB">8192<`, "org.qemu.guest_agent.0",
			"<name>" + name + "</name>", `<source file="/pool/` + name + `.qcow2">`,
		} {
			if !strings.Contains(d.xml, want) {
				t.Errorf("domain XML lacks %s:\n%s", want, d.xml)
			}
		}
		if v := f.volumes[name]; !strings.Contains(v, `unit="bytes">42949672960<`) || !strings.Contains(v, "/pool/base.qcow2") {
			t.Errorf("volume XML: %s", v)
		}
	}
}

func TestVolumeKeepsBaseCapacityWhenDiskSizeSmaller(t *testing.T) {
	c := baseConfig()
	c.DiskSizeGiB = 1
	g, f := newGroup(t, c, false)
	_, _ = g.Increase(context.Background(), 1)
	for _, v := range f.volumes {
		if !strings.Contains(v, `unit="bytes">10737418240<`) {
			t.Fatalf("capacity shrank below base: %s", v)
		}
	}
}

func authorizedFromPEM(t *testing.T, pemKey []byte) string {
	t.Helper()
	s, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		t.Fatalf("ConnectInfo key does not parse: %v", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
}

func TestGeneratedKeySeedsPublicHalfAndConnectInfoReturnsPrivate(t *testing.T) {
	openPort(t)
	g, f := newGroup(t, baseConfig(), false)
	if n, _ := g.Increase(context.Background(), 2); n != 2 {
		t.Fatal("not created")
	}
	var pubs []string
	for name, d := range f.domains {
		info, err := g.ConnectInfo(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		pub := authorizedFromPEM(t, info.Key)
		want := "io.systemd.credential:ssh.authorized_keys.root=" + pub
		if !strings.Contains(d.xml, want) {
			t.Fatalf("domain does not carry the public half of the returned key:\n%s", d.xml)
		}
		pubs = append(pubs, pub)
	}
	if pubs[0] != pubs[1] {
		t.Fatal("key generated per instance, want one per Init")
	}
}

func TestCredentialNameDerivesFromUsername(t *testing.T) {
	for _, tc := range []struct{ username, want string }{
		{"runner", "ssh.authorized_keys.runner"},
		{"", "ssh.authorized_keys.root"},
	} {
		f := newFake()
		g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
		_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{
			ConnectorConfig: provider.ConnectorConfig{Username: tc.username},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = g.Increase(context.Background(), 1)
		for _, d := range f.domains {
			if !strings.Contains(d.xml, "io.systemd.credential:"+tc.want+"=ssh-ed25519 ") {
				t.Fatalf("username %q: want credential %s in %s", tc.username, tc.want, d.xml)
			}
		}
	}
}

func TestInitRejectsUsernameThatCannotNameACredential(t *testing.T) {
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return newFake(), nil }}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: "a=b"},
	})
	if err == nil || !strings.Contains(err.Error(), "username") {
		t.Fatalf("err=%v", err)
	}
}

func TestStaticCredentialsSeedNothingAndPassKeyThrough(t *testing.T) {
	openPort(t)
	f := newFake()
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Username: "runner", Key: []byte("configured"), UseStaticCredentials: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = g.Increase(context.Background(), 1)
	for name, d := range f.domains {
		if strings.Contains(d.xml, "credential") || strings.Contains(d.xml, "sysinfo") {
			t.Fatalf("static mode seeded a credential: %s", d.xml)
		}
		info, err := g.ConnectInfo(context.Background(), name)
		if err != nil || string(info.Key) != "configured" || !info.UseStaticCredentials || info.Username != "runner" {
			t.Fatalf("info=%+v err=%v", info, err)
		}
	}
}

// A listing that failed must not read as a host without volumes or domains.
func TestFailedListingRemovesNothing(t *testing.T) {
	boom := errors.New("connection reset")
	for name, fault := range map[string]func(*fakeClient){
		"volumes": func(f *fakeClient) { f.listVolErr = boom },
		"domains": func(f *fakeClient) { f.listDomErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			g, f := newGroup(t, efiConfig(), false)
			live := f.addInstance(t, "00000001", nil)
			fault(f)
			err := g.Update(context.Background(), func(i string, s provider.State) { t.Errorf("reported %s as %s", i, s) })
			if !errors.Is(err, boom) {
				t.Errorf("Update err=%v", err)
			}
			f.listVolErr, f.listDomErr = nil, boom
			if done, err := g.Decrease(context.Background(), []string{live}); len(done) != 0 || !errors.Is(err, boom) {
				t.Errorf("Decrease = %v, %v", done, err)
			}
			if f.domains[live] == nil || len(f.volumes) != 2 {
				t.Errorf("domains %v, volumes %v", f.domains, f.volumes)
			}
		})
	}
}

func TestUpdateGoesOnPastAnOrphanVolumeItCannotDelete(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	live := f.addInstance(t, "00000003", nil)
	stuck, free := strings.Replace(live, "00000003", "00000001", 1), strings.Replace(live, "00000003", "00000002", 1)
	f.volumes[stuck], f.volumes[free] = "", ""
	f.deleteVolErr = func(name string) error {
		if name == stuck {
			return errors.New("volume in use")
		}
		return nil
	}
	if got := states(t, g); len(got) != 1 || got[live] != provider.StateRunning {
		t.Fatalf("reported %v", got)
	}
	if !slices.Equal(f.deletedVolumes, []string{free}) {
		t.Fatalf("deleted %v, want %s", f.deletedVolumes, free)
	}
}

// An instance is reported removed only once its volumes are gone too, so that
// the caller asks again for the one whose volume is left.
func TestDecreaseLeavesOutAnInstanceWhoseVolumeStays(t *testing.T) {
	for _, stuck := range []func(string) string{nvramName, func(name string) string { return name }} {
		g, f := newGroup(t, efiConfig(), false)
		a, b := f.addInstance(t, "00000001", nil), f.addInstance(t, "00000002", nil)
		inUse := errors.New("volume in use")
		f.deleteVolErr = func(name string) error {
			if name == stuck(a) {
				return inUse
			}
			return nil
		}
		if done, err := g.Decrease(context.Background(), []string{a}); len(done) != 0 || !errors.Is(err, inUse) {
			t.Fatalf("%s stuck: Decrease = %v, %v", stuck(a), done, err)
		}
		if done, err := g.Decrease(context.Background(), []string{a, b}); !slices.Equal(done, []string{b}) || err != nil {
			t.Fatalf("%s stuck: Decrease of both = %v, %v", stuck(a), done, err)
		}
		f.deleteVolErr = nil
		if done, err := g.Decrease(context.Background(), []string{a}); !slices.Equal(done, []string{a}) || err != nil || len(f.volumes) != 0 {
			t.Fatalf("%s free again: Decrease = %v, %v, volumes %v", stuck(a), done, err, f.volumes)
		}
	}
}

func TestFailedCreateDeletesTheDiskWhenNVRAMStays(t *testing.T) {
	g, f := newGroup(t, efiConfig(), false)
	f.createErr = errors.New("no firmware")
	f.deleteVolErr = func(name string) error {
		if name != domainOfVolume(name) {
			return errors.New("volume in use")
		}
		return nil
	}
	if n, err := g.Increase(context.Background(), 1); n != 0 || !errors.Is(err, f.createErr) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.volumes) != 1 || len(f.deletedVolumes) != 1 {
		t.Fatalf("volumes left %v, deleted %v", f.volumes, f.deletedVolumes)
	}
}

func TestDecreaseIsIdempotent(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	var name string
	for n := range f.domains {
		name = n
	}
	for i := 0; i < 2; i++ {
		done, err := g.Decrease(context.Background(), []string{name})
		if err != nil || len(done) != 1 || done[0] != name {
			t.Fatalf("pass %d: %v %v", i, done, err)
		}
	}
	if len(f.domains) != 0 || len(f.volumes) != 0 {
		t.Fatal("instance not removed")
	}
}

func TestDecreaseRemovesVolumeWhenDomainAlreadyGone(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	for n := range f.domains {
		delete(f.domains, n)
		if done, err := g.Decrease(context.Background(), []string{n}); err != nil || len(done) != 1 {
			t.Fatalf("%v %v", done, err)
		}
	}
	if len(f.volumes) != 0 {
		t.Fatal("volume survived")
	}
}

func TestDecreaseRefusesNamesItDidNotMint(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	f.volumes["job-stranger"] = "<volume/>"
	done, err := g.Decrease(context.Background(), []string{"job-stranger", "unrelated"})
	if err == nil || len(done) != 0 {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if len(f.deletedVolumes) != 0 || len(f.destroyed) != 0 {
		t.Fatal("deleted something it did not own")
	}
}

func TestDomainOwnershipIsMetadataAndVolumesAreNameTag(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	add := func(name, prefix string) {
		x, _ := domainXML(domainSpec{Name: name, Prefix: prefix, Network: "n", DiskPath: "/p", VCPU: 1, MemoryMiB: 1})
		if err := f.CreateDomain(context.Background(), x); err != nil {
			t.Fatal(err)
		}
	}
	custom := "job-custom"
	add(custom, g.NamePrefix)
	f.volumes[custom] = "<volume/>"
	minted := g.NamePrefix + prefixTag(g.NamePrefix) + "-deadbeef"
	add(minted, "job-a-")

	got := states(t, g)
	if len(got) != 1 || got[custom] != provider.StateRunning {
		t.Fatalf("Update reported %v", got)
	}
	done, err := g.Decrease(context.Background(), []string{minted})
	if err == nil || len(done) != 0 || f.domains[minted] == nil {
		t.Fatalf("removed a foreign-metadata domain: %v %v", done, err)
	}
	done, err = g.Decrease(context.Background(), []string{custom})
	if err != nil || len(done) != 1 || f.domains[custom] != nil {
		t.Fatalf("Decrease = %v, %v", done, err)
	}
	if _, ok := f.volumes[custom]; !ok {
		t.Fatal("deleted a volume under a name it did not mint")
	}
}

func TestInitAndShutdownDeleteNothing(t *testing.T) {
	f := newFake()
	mine := "job-" + prefixTag("job-") + "-aaaaaaaa"
	f.volumes[mine] = "<volume/>"
	x, _ := domainXML(domainSpec{Name: mine, Prefix: "job-", Network: "n", DiskPath: "/p", VCPU: 1, MemoryMiB: 1})
	_ = f.CreateDomain(context.Background(), x)
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
	if got := states(t, g); got[mine] != provider.StateRunning {
		t.Fatalf("existing instance not reported: %v", got)
	}
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.destroyed) != 0 || len(f.deletedVolumes) != 0 || len(f.domains) != 1 || len(f.volumes) != 1 {
		t.Fatalf("destroyed=%v deleted=%v", f.destroyed, f.deletedVolumes)
	}
	if !f.closed {
		t.Fatal("connection left open")
	}
}

func TestInitFailsNamingMissingBaseVolume(t *testing.T) {
	f := newFake()
	f.baseErr = fmt.Errorf("volume: %w", ErrNotFound)
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err == nil || !strings.Contains(err.Error(), "golden") || !f.closed {
		t.Fatalf("err=%v closed=%v", err, f.closed)
	}
}

func TestInitReportsMaxSize(t *testing.T) {
	f := newFake()
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
	info, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err != nil || info.MaxSize != 4 {
		t.Fatalf("%+v %v", info, err)
	}
}

func TestUnsetMaxSizeIsUnbounded(t *testing.T) {
	c := baseConfig()
	c.MaxSize = 0
	g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return newFake(), nil }}
	info, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err != nil || info.MaxSize != math.MaxInt32 {
		t.Fatalf("%+v %v", info, err)
	}
}

func TestStoppedDomainIsRunningAndUnhealthy(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	for _, d := range f.domains {
		d.running = false
	}
	got := states(t, g)
	if len(got) != 1 {
		t.Fatalf("states %v", got)
	}
	for name, s := range got {
		if s != provider.StateRunning {
			t.Fatalf("state %v", s)
		}
		if err := g.Heartbeat(context.Background(), name); !errors.Is(err, provider.ErrInstanceUnhealthy) {
			t.Fatalf("stopped heartbeat = %v", err)
		}
	}
}

func TestNestedPrefixesNeverMatchEachOthersInstances(t *testing.T) {
	outer := baseConfig()
	inner := baseConfig()
	inner.NamePrefix = "job-a-"
	f := newFake()
	mk := func(c Config) *InstanceGroup {
		g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
			t.Fatal(err)
		}
		return g
	}
	outerG, innerG := mk(outer), mk(inner)
	if n, _ := innerG.Increase(context.Background(), 1); n != 1 {
		t.Fatal("not created")
	}
	var theirs string
	for n := range f.domains {
		theirs = n
	}
	orphan := inner.NamePrefix + prefixTag(inner.NamePrefix) + "-deadbeef"
	f.volumes[orphan] = "<volume/>"
	if got := states(t, outerG); len(got) != 0 {
		t.Fatalf("outer Update saw %v", got)
	}
	if _, ok := f.volumes[orphan]; !ok || len(f.deletedVolumes) != 0 {
		t.Fatalf("outer reaped the inner prefix's volume: %v", f.deletedVolumes)
	}
	done, err := outerG.Decrease(context.Background(), []string{theirs, orphan})
	if err == nil || len(done) != 0 || f.domains[theirs] == nil || f.volumes[theirs] == "" {
		t.Fatalf("outer removed the inner prefix's instance: %v %v", done, err)
	}
}

func TestCreateFinishingDuringUpdateIsNotReaped(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	name, _ := g.newName()
	g.track(name)
	f.volumes[name] = "<volume/>"
	f.afterListVolumes = func() {
		xml, _ := domainXML(domainSpec{Name: name, Prefix: g.NamePrefix, Network: "n", DiskPath: "/p", VCPU: 1, MemoryMiB: 1})
		_ = f.CreateDomain(context.Background(), xml)
		g.untrack(name)
	}
	if got := states(t, g); got[name] != provider.StateRunning || len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if _, ok := f.volumes[name]; !ok || len(f.deletedVolumes) != 0 {
		t.Fatalf("finished create reaped: %v", f.deletedVolumes)
	}
}

func TestConnectInfoWaitsForGuestAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		f.agentErr = errors.New("agent not connected")
		go func() {
			time.Sleep(connectWait - 1500*time.Millisecond)
			f.mu.Lock()
			f.agentErr = nil
			f.addrs = []string{"127.0.0.1", "fe80::1", "fd00::5", "10.9.8.7"}
			f.mu.Unlock()
		}()
		info, err := g.ConnectInfo(context.Background(), name)
		if err != nil || info.InternalAddr != "10.9.8.7" || info.ExternalAddr != "10.9.8.7" || info.ID != name {
			t.Fatalf("%+v %v", info, err)
		}
	})
}

func TestConnectInfoUsesAgentAddressOverLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		f.leaseAddrs = []string{"10.5.5.5"}
		info, err := g.ConnectInfo(context.Background(), name)
		if err != nil || info.InternalAddr != "10.1.2.3" {
			t.Fatalf("%+v %v", info, err)
		}
	})
}

func TestConnectInfoFallsBackToLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, agent := range []error{errors.New("agent not connected"), nil} {
			openPort(t)
			g, f := newGroup(t, baseConfig(), false)
			_, _ = g.Increase(context.Background(), 1)
			var name string
			for n := range f.domains {
				name = n
			}
			f.agentErr = agent
			if agent == nil {
				f.addrs = []string{"127.0.0.1", "fe80::1"}
			}
			f.leaseAddrs = []string{"10.5.5.5"}
			info, err := g.ConnectInfo(context.Background(), name)
			if err != nil || info.InternalAddr != "10.5.5.5" || info.ExternalAddr != "10.5.5.5" {
				t.Fatalf("agent=%v: %+v %v", agent, info, err)
			}
			if err := g.Heartbeat(context.Background(), name); err != nil {
				t.Fatalf("heartbeat: %v", err)
			}
		}
	})
}

func TestConnectInfoIgnoresUnusableLeaseAddresses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		f.agentErr = errors.New("agent not connected")
		f.leaseAddrs = []string{"127.0.0.1", "fe80::1"}
		if info, err := g.ConnectInfo(context.Background(), name); err == nil {
			t.Fatalf("used an unusable lease address %q", info.InternalAddr)
		}
	})
}

func TestConnectInfoErrorCarriesTheAgentAndLeaseState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		for _, tc := range []struct {
			leaseErr error
			leases   []string
			want     string
		}{
			{leaseErr: errors.New("lease lookup refused"), want: "agent not connected; leases: lease lookup refused"},
			{leases: []string{"fe80::1"}, want: "agent not connected; leases: no usable lease"},
		} {
			g, f := newGroup(t, baseConfig(), false)
			_, _ = g.Increase(context.Background(), 1)
			var name string
			for n := range f.domains {
				name = n
			}
			f.agentErr = errors.New("agent not connected")
			f.leaseErr, f.leaseAddrs = tc.leaseErr, tc.leases
			_, err := g.ConnectInfo(context.Background(), name)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		}
	})
}

func TestConnectInfoIsBoundedAndNamesTheFix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		f.agentErr = errors.New("agent not connected")
		f.leaseErr = errors.New("no lease")
		start := time.Now()
		_, err := g.ConnectInfo(context.Background(), name)
		if err == nil || !strings.Contains(err.Error(), "qemu-guest-agent") || time.Since(start) != connectWait {
			t.Fatalf("err=%v after %s", err, time.Since(start))
		}
	})
}

func TestConnectInfoWaitsForSSHPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		var tries int
		var dialed string
		dialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
			tries++
			dialed = addr
			if tries < 4 {
				return nil, errors.New("refused")
			}
			c, s := net.Pipe()
			_ = s.Close()
			return c, nil
		}
		start := time.Now()
		info, err := g.ConnectInfo(context.Background(), name)
		if err != nil || info.InternalAddr != "10.1.2.3" || tries != 4 || dialed != "10.1.2.3:22" || time.Since(start) != 3*pollInterval {
			t.Fatalf("info=%+v err=%v tries=%d dialed=%q after %s", info, err, tries, dialed, time.Since(start))
		}
	})
}

func TestConnectInfoFailsWhenSSHPortNeverOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openPort(t)
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		dialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
		start := time.Now()
		_, err := g.ConnectInfo(context.Background(), name)
		if err == nil || !strings.Contains(err.Error(), "ssh port") || time.Since(start) != connectWait {
			t.Fatalf("err=%v after %s", err, time.Since(start))
		}
	})
}

func TestConnectInfoHonoursContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, f := newGroup(t, baseConfig(), false)
		_, _ = g.Increase(context.Background(), 1)
		var name string
		for n := range f.domains {
			name = n
		}
		f.agentErr = errors.New("agent not connected")
		ctx, cancel := context.WithTimeout(context.Background(), connectWait/2)
		defer cancel()
		start := time.Now()
		if _, err := g.ConnectInfo(ctx, name); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != connectWait/2 {
			t.Fatalf("err=%v after %s", err, time.Since(start))
		}
	})
}

func TestConnectInfoFailsFastForMissingDomain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := newGroup(t, baseConfig(), false)
		start := time.Now()
		_, err := g.ConnectInfo(context.Background(), "job-gone")
		if !errors.Is(err, ErrNotFound) || time.Since(start) != 0 {
			t.Fatalf("err=%v after %s", err, time.Since(start))
		}
	})
}

func TestHeartbeatNeedsRunningDomainAndOpenPort(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	var name string
	for n := range f.domains {
		name = n
	}
	var dialed string
	orig := dialContext
	t.Cleanup(func() { dialContext = orig })
	dialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		c, s := net.Pipe()
		_ = s.Close()
		return c, nil
	}
	if err := g.Heartbeat(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if dialed != "10.1.2.3:22" {
		t.Fatalf("dialed %q", dialed)
	}

	g.settings.ProtocolPort = 2222
	if err := g.Heartbeat(context.Background(), name); err != nil || dialed != "10.1.2.3:2222" {
		t.Fatalf("err=%v dialed %q", err, dialed)
	}
	g.settings.ProtocolPort = 0

	dialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	if err := g.Heartbeat(context.Background(), name); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("closed port healthy: %v", err)
	}

	dialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("dialed a stopped domain")
		return nil, nil
	}
	f.domains[name].running = false
	if err := g.Heartbeat(context.Background(), name); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("stopped domain healthy: %v", err)
	}
	if err := g.Heartbeat(context.Background(), "job-gone"); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("missing domain healthy: %v", err)
	}
}

func TestSuspendResumeUnsupported(t *testing.T) {
	g, _ := newGroup(t, baseConfig(), false)
	if _, err := g.Suspend(context.Background(), nil); !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
		t.Fatal(err)
	}
	if _, err := g.Resume(context.Background(), nil); !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
		t.Fatal(err)
	}
}

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"pool", func(c *Config) { c.PoolName = "" }, "pool_name"},
		{"base", func(c *Config) { c.BaseVolumeName = "" }, "base_volume_name"},
		{"prefix missing", func(c *Config) { c.NamePrefix = "" }, "name_prefix"},
		{"prefix no dash", func(c *Config) { c.NamePrefix = "job" }, "end in '-'"},
		{"prefix slash", func(c *Config) { c.NamePrefix = "a/b-" }, "name_prefix"},
		{"max_size negative", func(c *Config) { c.MaxSize = -1 }, "max_size"},
		{"negative", func(c *Config) { c.MemoryMiB = -1 }, "negative"},
		{"admit without lock", func(c *Config) { c.AdmitCommand = "true" }, "lock_file"},
		{"budget without lock", func(c *Config) { c.MemoryBudgetMiB = map[string]int{"/machine/ci": 8192} }, "memory_budget_mib requires lock_file"},
		{"reserve without lock", func(c *Config) { c.ReservedHostMemoryMiB = 1 }, "reserved_host_memory_mib requires lock_file"},
		{"budget of an empty partition name", func(c *Config) {
			c.LockFile, c.MemoryBudgetMiB = "/run/lock", map[string]int{"": 8192}
		}, `memory_budget_mib has an empty partition name; write "/"`},
		{"budget of a partition below", func(c *Config) {
			c.LockFile, c.MemoryBudgetMiB = "/run/lock", map[string]int{"/machine/ci": 8192, "/machine/ci/forks": 8192}
		}, `"/machine/ci/forks", but instances start in /machine/ci`},
		{"budget of a partition sharing a string prefix", func(c *Config) {
			c.LockFile, c.MemoryBudgetMiB = "/run/lock", map[string]int{"/machine/c": 8192}
		}, `"/machine/c", but`},
		{"instance over budget by its overhead", func(c *Config) {
			c.LockFile, c.MemoryBudgetMiB = "/run/lock", map[string]int{"/machine/ci": 5119}
		}, "gives /machine/ci 5119 MiB, but one instance needs 5120 MiB"},
		{"negative overhead", func(c *Config) { c.MemoryOverheadMiB = -1 }, "memory_overhead_mib"},
		{"negative reserve", func(c *Config) { c.ReservedHostMemoryMiB = -1 }, "reserved_host_memory_mib"},
		{"reap_after without a unit", func(c *Config) { c.ReapAfter = "90" }, "reap_after"},
		{"reap_after too short", func(c *Config) { c.ReapAfter = "4m59s" }, "at least 5m"},
		{"multiline title", func(c *Config) { c.Title = "a\nb" }, "title"},
		{"relative partition", func(c *Config) { c.ResourcePartition = "machine/ci" }, "resource_partition"},
		{"firmware unset", func(c *Config) { c.Firmware = "" }, "firmware is required"},
		{"unknown firmware", func(c *Config) { c.Firmware = "uefi" }, "firmware"},
		{"secure boot on bios", func(c *Config) { c.SecureBoot = true }, "secure_boot requires"},
		{"secure boot on explicit bios", func(c *Config) { c.Firmware, c.SecureBoot = "bios", true }, "secure_boot requires"},
		{"efi without template", func(c *Config) { c.Firmware = "efi" }, "nvram_template is required"},
		{"template on bios", func(c *Config) { c.NVRAMTemplate = "tmpl" }, "nvram_template requires"},
		{"secure boot without template", func(c *Config) { c.Firmware, c.SecureBoot = "efi", true }, "nvram_template is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := baseConfig()
			tc.mutate(&c)
			err := c.normalize()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want mention of %q", err, tc.want)
			}
		})
	}
}

func TestConfigAcceptsWholeHostBudget(t *testing.T) {
	c := baseConfig()
	c.LockFile, c.MemoryBudgetMiB = "/run/lock", map[string]int{"/": 8192}
	if err := c.normalize(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigDefaults(t *testing.T) {
	c := Config{PoolName: "p", BaseVolumeName: "b", NamePrefix: "job-", MaxSize: 1, Firmware: "bios"}
	if err := c.normalize(); err != nil {
		t.Fatal(err)
	}
	if c.URI != "qemu:///system" || c.NetworkName != "default" ||
		c.VCPUCount != 2 || c.MemoryMiB != 4096 || c.Firmware != "bios" || c.SecureBoot {
		t.Fatalf("%+v", c)
	}
}

func TestUnknownKeyFailsInitNamingIt(t *testing.T) {
	raw := `{"pool_name":"p","base_volume_name":"b","name_prefix":"job-","max_size":1,"firmware":"bios","vpcu_count":2}`
	g := &InstanceGroup{connect: func(string) (Client, error) { return newFake(), nil }}
	if err := json.Unmarshal([]byte(raw), g); err != nil {
		t.Fatalf("decode error must wait for Init: %v", err)
	}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err == nil || !strings.Contains(err.Error(), "vpcu_count") {
		t.Fatalf("err=%v", err)
	}
	raw = `{"pool_name":"p","base_volume_name":"b","name_prefix":"job-","max_size":1,"firmware":"bios","ssh_credential_name":"k"}`
	g = &InstanceGroup{connect: func(string) (Client, error) { return newFake(), nil }}
	if err := json.Unmarshal([]byte(raw), g); err != nil {
		t.Fatal(err)
	}
	_, err = g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err == nil || !strings.Contains(err.Error(), "ssh_credential_name") {
		t.Fatalf("err=%v", err)
	}
	good := `{"pool_name":"p","base_volume_name":"b","name_prefix":"job-","max_size":1,"firmware":"bios","vcpu_count":2}`
	g = &InstanceGroup{connect: func(string) (Client, error) { return newFake(), nil }}
	if err := json.Unmarshal([]byte(good), g); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
}

func TestPickAddress(t *testing.T) {
	tests := []struct {
		in   []string
		want string
	}{
		{[]string{"fd00::5", "10.0.0.2"}, "10.0.0.2"},
		{[]string{"127.0.0.1", "::1", "169.254.1.1", "fe80::1"}, ""},
		{[]string{"fd00::5"}, "fd00::5"},
		{[]string{"junk", "0.0.0.0", "192.168.1.4"}, "192.168.1.4"},
		{[]string{"224.0.0.1", "ff02::1", "255.255.255.255"}, ""},
	}
	for _, tc := range tests {
		if got := pickAddress(tc.in); got != tc.want {
			t.Errorf("pickAddress(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLockWaitHonoursContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "lock")
		unlock, err := acquireLock(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), lockTimeout/2)
		defer cancel()
		start := time.Now()
		if _, err := acquireLock(ctx, path); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != lockTimeout/2 {
			t.Fatalf("err=%v after %s", err, time.Since(start))
		}
		unlock()
		u2, err := acquireLock(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		u2()
	})
}

type lockSwitchClient struct {
	*fakeClient
	g    *InstanceGroup
	held string
	once sync.Once
}

func (c *lockSwitchClient) CreateDomain(ctx context.Context, xml string) error {
	err := c.fakeClient.CreateDomain(ctx, xml)
	c.once.Do(func() { c.g.LockFile = c.held })
	return err
}

func TestLockTimeoutAfterProgressReturnsCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		held := filepath.Join(dir, "held")
		unlock, err := acquireLock(context.Background(), held)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		c := baseConfig()
		c.LockFile = filepath.Join(dir, "free")
		f := newFake()
		cl := &lockSwitchClient{fakeClient: f, held: held}
		g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return cl, nil }}
		cl.g = g
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		n, err := g.Increase(context.Background(), 3)
		if n != 1 || err != nil || time.Since(start) != lockTimeout {
			t.Fatalf("Increase = %d, %v after %s", n, err, time.Since(start))
		}
		if len(f.domains) != 1 {
			t.Fatalf("domains = %d, want 1", len(f.domains))
		}
	})
}

func TestLockTimeoutRefusesIncrease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := baseConfig()
		c.LockFile = filepath.Join(t.TempDir(), "lock")
		g, f := newGroup(t, c, false)
		unlock, err := acquireLock(context.Background(), c.LockFile)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		n, err := g.Increase(context.Background(), 3)
		if n != 0 || !errors.Is(err, errLockTimedOut) || time.Since(start) != lockTimeout {
			t.Fatalf("Increase = %d, %v after %s", n, err, time.Since(start))
		}
		if len(f.volumes) != 0 || len(f.domains) != 0 {
			t.Fatal("timed-out wait created resources")
		}
		unlock()
		if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
			t.Fatalf("after release Increase = %d, %v", n, err)
		}
	})
}

// The command and its children are real processes, so this test waits in real
// time. The background child redirects its output, so that only the pipe it holds
// open for writing tells whether it outlived the kill.
func TestHungAdmitCommandIsKilledAndReleasesLock(t *testing.T) {
	productionBackoff(t)
	old := admitTimeout
	admitTimeout = 200 * time.Millisecond
	t.Cleanup(func() { admitTimeout = old })
	dir := t.TempDir()
	held := filepath.Join(dir, "held")
	if err := syscall.Mkfifo(held, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(held, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	c := baseConfig()
	c.LockFile = filepath.Join(dir, "lock")
	runs := filepath.Join(dir, "runs")
	c.AdmitCommand = "echo run >>" + runs + "; echo waiting for room; sleep 20 >" + held + " 2>&1 & sleep 30"
	g, f := newGroup(t, c, false)
	start := time.Now()
	n, err := g.Increase(context.Background(), 4)
	if n != 0 || !errors.Is(err, errAdmissionRefused) || !errors.Is(err, errAdmitKilled) || !strings.Contains(err.Error(), "did not finish in ") || !strings.Contains(err.Error(), "waiting for room") {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if got, err := os.ReadFile(runs); err != nil || string(got) != "run\n" {
		t.Fatalf("admit_command runs = %q, %v; want one", got, err)
	}
	if err := g.heldRefusal(); err == nil {
		t.Fatal("a hung admit_command left no hold")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
	if len(f.volumes) != 0 || len(f.domains) != 0 {
		t.Fatal("hung admission created resources")
	}
	unlock, err := acquireLock(context.Background(), c.LockFile)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	// A read finds the end of the pipe once no process holds it for writing.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		n, err := syscall.Read(fd, make([]byte, 1))
		if n == 0 && err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("admit_command child outlived its kill: read %d, %v", n, err)
		}
	}
}

func TestCancelledAdmitCommandIsNoRefusal(t *testing.T) {
	productionBackoff(t)
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	c := baseConfig()
	c.LockFile = filepath.Join(dir, "lock")
	c.AdmitCommand = "touch " + started + "; exec sleep 30"
	g, _ := newGroup(t, c, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(started); err == nil {
				return
			}
		}
	}()
	if n, err := g.Increase(ctx, 1); n != 0 || !errors.Is(err, context.Canceled) || errors.Is(err, errAdmissionRefused) {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if err := g.heldRefusal(); err != nil {
		t.Fatalf("a cancelled create left a hold: %v", err)
	}
}

// The exit status alone decides, even when something the command started in the
// background still holds its output.
func TestAdmitCommandMayLeaveAProcessBehind(t *testing.T) {
	old := admitOutputWait
	admitOutputWait = 50 * time.Millisecond
	t.Cleanup(func() { admitOutputWait = old })
	for exit, admitted := range map[string]int{"0": 1, "1": 0} {
		c := baseConfig()
		c.LockFile = filepath.Join(t.TempDir(), "lock")
		c.AdmitCommand = "sleep 3 & exit " + exit
		g, _ := newGroup(t, c, false)
		if n, err := g.Increase(context.Background(), 1); n != admitted || (err == nil) != (admitted == 1) {
			t.Errorf("exit %s: Increase = %d, %v", exit, n, err)
		}
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Skip("no /dev/fd")
	}
	return len(ents)
}

func TestLockReleaseAndCancelledWaitCloseTheirDescriptor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "lock")
		before := openFDs(t)
		for range 5 {
			unlock, err := acquireLock(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
		}
		if got := openFDs(t); got != before {
			t.Fatalf("release leaked descriptors: %d -> %d", before, got)
		}
		unlock, err := acquireLock(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		held := openFDs(t)
		for range 5 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_, err := acquireLock(ctx, path)
			cancel()
			if err == nil {
				t.Fatal("got a held lock")
			}
		}
		if got := openFDs(t); got != held {
			t.Fatalf("cancelled wait leaked descriptors: %d -> %d", held, got)
		}
		unlock()
	})
}

func TestIncreaseWithCancelledContextCreatesNothing(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n, err := g.Increase(ctx, 3)
	if n != 0 || err == nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if len(f.volumes) != 0 || len(f.domains) != 0 {
		t.Fatal("cancelled Increase created resources")
	}
}

func TestCancelledCreateStillRemovesItsVolume(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	ctx, cancel := context.WithCancel(context.Background())
	f.createErr = errors.New("start interrupted")
	f.onCreateDomain = cancel
	n, err := g.Increase(ctx, 1)
	if n != 0 || err == nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if len(f.volumes) != 0 {
		t.Fatalf("volume left behind: %v", f.volumes)
	}
}

func TestFirstAdmissionRefusalStopsIncrease(t *testing.T) {
	c := baseConfig()
	c.LockFile = filepath.Join(t.TempDir(), "lock")
	marker := filepath.Join(t.TempDir(), "calls")
	c.AdmitCommand = "echo x >> " + marker + "; false"
	g, _ := newGroup(t, c, false)
	n, err := g.Increase(context.Background(), 3)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "admission refused") {
		t.Fatalf("n=%d err=%v", n, err)
	}
	b, _ := os.ReadFile(marker)
	if strings.Count(string(b), "x") != 1 {
		t.Fatalf("admit ran %q, want once", b)
	}
}

func TestPartialDecreaseReturnsNilError(t *testing.T) {
	g, _ := newGroup(t, baseConfig(), false)
	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	_ = g.Update(context.Background(), func(n string, _ provider.State) { names = append(names, n) })
	done, err := g.Decrease(context.Background(), append(names, "foreign"))
	if len(done) != 1 || err != nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
	done, err = g.Decrease(context.Background(), []string{"foreign"})
	if len(done) != 0 || err == nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestLockFileCanBeReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens read-only files for writing")
	}
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	unlock, err := acquireLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestLockOpensExistingFileWithoutCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var flags []int
	orig := openFile
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		flags = append(flags, flag)
		return orig(name, flag, perm)
	}
	t.Cleanup(func() { openFile = orig })
	unlock, err := acquireLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if len(flags) != 1 || flags[0]&os.O_CREATE != 0 {
		t.Fatalf("open flags %v, want one open without O_CREATE", flags)
	}
}

// The lock is what keeps two entries from admitting against the same room, so
// without it nothing may start.
func TestIncreaseWithoutTheLockStartsNothing(t *testing.T) {
	orig := openFile
	t.Cleanup(func() { openFile = orig })
	for want, open := range map[string]func(string, int, os.FileMode) (*os.File, error){
		"opening lock_file": func(string, int, os.FileMode) (*os.File, error) { return nil, os.ErrPermission },
		"locking": func(name string, flag int, perm os.FileMode) (*os.File, error) {
			f, err := orig(name, flag, perm)
			_ = f.Close()
			return f, err
		},
	} {
		c := baseConfig()
		c.LockFile = filepath.Join(t.TempDir(), "lock")
		g, f := newGroup(t, c, false)
		openFile = open
		if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Increase = %d, %v, want an error with %q", n, err, want)
		}
		if len(f.createdVolumes) != 0 || len(f.domains) != 0 {
			t.Errorf("%s: volumes %v, domains %v", want, f.createdVolumes, f.domains)
		}
	}
}

func TestLockCreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	unlock, err := acquireLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerKeyIsRejectedAsUnknown(t *testing.T) {
	raw := `{"pool_name":"p","base_volume_name":"b","name_prefix":"job-","max_size":1,"owner":"x"}`
	g := &InstanceGroup{connect: func(string) (Client, error) { return newFake(), nil }}
	if err := json.Unmarshal([]byte(raw), g); err != nil {
		t.Fatal(err)
	}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("err=%v", err)
	}
}

func TestInitGroupIDIsPoolAndPrefix(t *testing.T) {
	f := newFake()
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
	info, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err != nil || info.ID != "libvirt/pool/job-" {
		t.Fatalf("ID = %q, %v", info.ID, err)
	}
}

func initEFI(t *testing.T, version uint64, verr error) (*fakeClient, error) {
	t.Helper()
	f := newFake()
	f.libVersion, f.libVersionErr = version, verr
	c := baseConfig()
	c.Firmware, c.NVRAMTemplate = "efi", "tmpl"
	g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	return f, err
}

func TestInitEFIRequiresLibvirt92(t *testing.T) {
	for _, v := range []uint64{9001000, 8000000, 9001999} {
		f, err := initEFI(t, v, nil)
		if err == nil || !strings.Contains(err.Error(), "9.2.0") || !f.closed {
			t.Fatalf("version %d: err=%v closed=%v", v, err, f.closed)
		}
	}
	for _, v := range []uint64{9002000, 10010000} {
		if _, err := initEFI(t, v, nil); err != nil {
			t.Fatalf("version %d: %v", v, err)
		}
	}
	if f, err := initEFI(t, 0, errors.New("boom")); err == nil || !f.closed {
		t.Fatalf("version read failure not reported: err=%v closed=%v", err, f.closed)
	}
}

func TestInitBIOSNeverAsksLibvirtVersion(t *testing.T) {
	f := newFake()
	f.libVersion, f.libVersionErr = 1000000, errors.New("must not be read")
	g := &InstanceGroup{Config: baseConfig(), connect: func(string) (Client, error) { return f, nil }}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
}

func TestInitRejectsFirmwareRules(t *testing.T) {
	for name, c := range map[string]Config{
		"secure_boot on bios": {Firmware: "bios", SecureBoot: true},
		"unknown firmware":    {Firmware: "coreboot"},
	} {
		cfg := baseConfig()
		cfg.Firmware, cfg.SecureBoot = c.Firmware, c.SecureBoot
		g := &InstanceGroup{Config: cfg, connect: func(string) (Client, error) { return newFake(), nil }}
		_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
		if err == nil || !strings.Contains(err.Error(), "plugin_config.") {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
}

func TestCreateEmitsFirmwareXML(t *testing.T) {
	c := baseConfig()
	c.Firmware, c.SecureBoot, c.NVRAMTemplate = "efi", true, "tmpl"
	g, f := newGroup(t, c, false)
	if n, err := g.Increase(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for _, d := range f.domains {
		for _, part := range []string{`<os firmware="efi">`, `name="secure-boot"`, `<smm state="on">`} {
			if !strings.Contains(d.xml, part) {
				t.Errorf("%s missing: %s", part, d.xml)
			}
		}
	}
}

func efiConfig() Config {
	c := baseConfig()
	c.Firmware, c.NVRAMTemplate = "efi", "tmpl"
	return c
}

func TestInitNVRAMTemplateRules(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fakeClient)
		want   string
	}{
		{"template volume absent", func(f *fakeClient) { f.templateErr = ErrNotFound }, "nvram template"},
		{"template format raw", func(f *fakeClient) { f.template.Format = "raw" }, `"tmpl" has format "raw"; plugin_config.nvram_template must be a qcow2 volume`},
		{"template format other", func(f *fakeClient) { f.template.Format = "vmdk" }, `has format "vmdk"; plugin_config.nvram_template must be a qcow2 volume`},
		{"template format unreported", func(f *fakeClient) { f.template.Format = "" }, `has format ""; plugin_config.nvram_template must be a qcow2 volume`},
		{"template format qcow2", func(f *fakeClient) { f.template.Format = "qcow2" }, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			tc.mutate(f)
			g := &InstanceGroup{Config: efiConfig(), connect: func(string) (Client, error) { return f, nil }}
			_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
			if tc.want == "" {
				if err != nil || f.closed {
					t.Fatalf("err=%v closed=%v", err, f.closed)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !f.closed {
				t.Fatalf("err=%v closed=%v", err, f.closed)
			}
		})
	}
}

func TestInitRejectsEFIWithoutTemplateAndTemplateWithoutEFI(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"efi alone":        func(c *Config) { c.NVRAMTemplate = "" },
		"secure boot":      func(c *Config) { c.NVRAMTemplate, c.SecureBoot = "", true },
		"template on bios": func(c *Config) { c.Firmware = "bios" },
	} {
		c := efiConfig()
		mutate(&c)
		g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return newFake(), nil }}
		_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
		if err == nil || !strings.Contains(err.Error(), "nvram_template") {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
}

func TestBIOSNeverTouchesNVRAM(t *testing.T) {
	g, f := newGroup(t, baseConfig(), false)
	if n, err := g.Increase(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.clones) != 0 || len(f.volumes) != 1 {
		t.Fatalf("clones=%v volumes=%v", f.clones, f.volumes)
	}
	for _, d := range f.domains {
		if strings.Contains(d.xml, "nvram") {
			t.Fatalf("bios domain carries nvram: %s", d.xml)
		}
		_, _ = g.Decrease(context.Background(), []string{d.info.Name})
	}
	if len(f.deletedVolumes) != 1 {
		t.Fatalf("deleted %v", f.deletedVolumes)
	}
}

func TestIncreaseClonesTemplateIntoNVRAMBeforeDomain(t *testing.T) {
	f := newFake()
	g := &InstanceGroup{Config: efiConfig(), connect: func(string) (Client, error) { return f, nil }}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
	f.onCreateDomain = func() {
		if len(f.clones) != 1 {
			t.Errorf("domain defined before the NVRAM clone: %v", f.clones)
		}
	}
	if n, err := g.Increase(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for name, d := range f.domains {
		nv := name + ".nvram"
		if _, ok := f.volumes[nv]; !ok || f.clones[0] != "tmpl>"+nv {
			t.Fatalf("volumes=%v clones=%v", f.volumes, f.clones)
		}
		if !g.ownsName(nv) || !strings.Contains(d.xml, `<nvram format="qcow2">/pool/`+nv+`</nvram>`) {
			t.Fatalf("ownership or xml: %s", d.xml)
		}
		if !strings.Contains(f.volumes[nv], `<format type="qcow2">`) {
			t.Fatalf("clone XML: %s", f.volumes[nv])
		}
	}
}

func TestDecreaseDeletesNVRAMWithDisk(t *testing.T) {
	g, f := newGroup(t, efiConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	var name string
	for n := range f.domains {
		name = n
	}
	done, err := g.Decrease(context.Background(), []string{name})
	if err != nil || len(done) != 1 || len(f.volumes) != 0 {
		t.Fatalf("done=%v err=%v volumes=%v", done, err, f.volumes)
	}
	f.volumes[name+".nvram"] = "<volume/>"
	if done, err := g.Decrease(context.Background(), []string{name}); err != nil || len(done) != 1 || len(f.volumes) != 0 {
		t.Fatalf("gone domain: done=%v err=%v volumes=%v", done, err, f.volumes)
	}
}

func TestFailedCreateDeletesNVRAM(t *testing.T) {
	g, f := newGroup(t, efiConfig(), false)
	f.createErr = errors.New("no firmware")
	if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.volumes) != 0 || len(f.clones) != 1 {
		t.Fatalf("leaked volumes=%v clones=%v", f.volumes, f.clones)
	}
}

func TestFailedNVRAMCloneDeletesDiskAndStartsNothing(t *testing.T) {
	g, f := newGroup(t, efiConfig(), false)
	f.cloneErr = errors.New("pool full")
	if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil || !strings.Contains(err.Error(), "pool full") {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.volumes) != 0 || len(f.domains) != 0 {
		t.Fatalf("leaked volumes=%v domains=%d", f.volumes, len(f.domains))
	}
}

func TestUpdateKeepsLiveNVRAMAndSweepsOrphanNVRAM(t *testing.T) {
	g, f := newGroup(t, efiConfig(), false)
	_, _ = g.Increase(context.Background(), 1)
	var live string
	for n := range f.domains {
		live = n
	}
	gone := "job-" + prefixTag("job-") + "-deadbeef"
	f.volumes[gone+".nvram"] = "<volume/>"
	inflight := "job-" + prefixTag("job-") + "-cafe0000"
	g.track(inflight)
	f.volumes[inflight+".nvram"] = "<volume/>"
	f.volumes["job-other.nvram"] = "<volume/>"
	if got := states(t, g); len(got) != 1 {
		t.Fatalf("Update = %v", got)
	}
	if _, ok := f.volumes[live+".nvram"]; !ok {
		t.Fatal("live instance's NVRAM deleted")
	}
	if _, ok := f.volumes[gone+".nvram"]; ok {
		t.Fatal("orphan NVRAM survived")
	}
	if _, ok := f.volumes[inflight+".nvram"]; !ok {
		t.Fatal("in-flight create's NVRAM deleted")
	}
	if _, ok := f.volumes["job-other.nvram"]; !ok {
		t.Fatal("foreign volume deleted")
	}
	g.untrack(inflight)
	states(t, g)
	if _, ok := f.volumes[inflight+".nvram"]; ok {
		t.Fatal("settled orphan NVRAM survived")
	}
}

func TestQcow2TemplateCarriesFormatAndCapacityIntoCloneAndDomain(t *testing.T) {
	f := newFake()
	f.template.Format, f.template.CapacityBytes = "qcow2", 540672
	g := &InstanceGroup{Config: efiConfig(), connect: func(string) (Client, error) { return f, nil }}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for name, d := range f.domains {
		nv := name + ".nvram"
		if !strings.Contains(d.xml, `<nvram format="qcow2">/pool/`+nv+`</nvram>`) {
			t.Fatalf("domain xml: %s", d.xml)
		}
		vol := f.volumes[nv]
		if !strings.Contains(vol, `<format type="qcow2">`) || !strings.Contains(vol, `>540672</capacity>`) {
			t.Fatalf("clone XML: %s", vol)
		}
	}
}

func TestCreateFailsAndDeletesDiskWhenTemplateUnreadable(t *testing.T) {
	g, f := newGroup(t, efiConfig(), false)
	f.templateErr = errors.New("template gone")
	n, err := g.Increase(context.Background(), 1)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "template gone") {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(f.volumes) != 0 || len(f.clones) != 0 || len(f.domains) != 0 {
		t.Fatalf("leaked volumes=%v clones=%v domains=%d", f.volumes, f.clones, len(f.domains))
	}
}

func tpmConfig() Config {
	c := baseConfig()
	c.TPM = true
	return c
}

func initWith(t *testing.T, c Config, f *fakeClient) error {
	t.Helper()
	g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	return err
}

func TestInitReadsCapsOnlyForHardwareKeys(t *testing.T) {
	f := newFake()
	if err := initWith(t, baseConfig(), f); err != nil || len(f.capsCalls) != 0 {
		t.Fatalf("err=%v calls=%v", err, f.capsCalls)
	}
	if err := initWith(t, tpmConfig(), f); err != nil || len(f.capsCalls) != 1 || f.capsCalls[0] != "" {
		t.Fatalf("err=%v calls=%v", err, f.capsCalls)
	}
	c := tpmConfig()
	c.Firmware, c.NVRAMTemplate = firmwareEFI, "tmpl"
	f = newFake()
	if err := initWith(t, c, f); err != nil || len(f.capsCalls) != 1 || f.capsCalls[0] != "q35" {
		t.Fatalf("err=%v calls=%v", err, f.capsCalls)
	}
}

func TestInitFailsWhenTPMUnsupported(t *testing.T) {
	cases := map[string]DomainCaps{
		"unsupported": {TPMModels: []string{"tpm-tis"}, TPMBackends: []string{"emulator"}, TPMVersions: []string{"2.0"}},
		"model":       {TPM: true, TPMModels: []string{"tpm-crb"}, TPMBackends: []string{"emulator"}, TPMVersions: []string{"2.0"}},
		"backend":     {TPM: true, TPMModels: []string{"tpm-tis"}, TPMBackends: []string{"passthrough"}, TPMVersions: []string{"2.0"}},
		"version":     {TPM: true, TPMModels: []string{"tpm-tis"}, TPMBackends: []string{"emulator"}, TPMVersions: []string{"1.2"}},
		"no versions": {TPM: true, TPMModels: []string{"tpm-tis"}, TPMBackends: []string{"emulator"}},
	}
	for name, caps := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			f.caps = &caps
			err := initWith(t, tpmConfig(), f)
			if err == nil || !f.closed {
				t.Fatalf("err=%v closed=%v", err, f.closed)
			}
			for _, want := range []string{"plugin_config.tpm", "swtpm", "8.6.0"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q missing from %v", want, err)
				}
			}
		})
	}
	f := newFake()
	f.capsErr = errors.New("boom")
	if err := initWith(t, tpmConfig(), f); err == nil || !strings.Contains(err.Error(), "boom") || !f.closed {
		t.Fatalf("err=%v closed=%v", err, f.closed)
	}
}

func TestTPMDomainCarriesNoVolumeAndVolumesOfUnchanged(t *testing.T) {
	g, f := newGroup(t, tpmConfig(), true)
	if n, err := g.Increase(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("Increase = %d %v", n, err)
	}
	for name, d := range f.domains {
		if !strings.Contains(d.xml, `<tpm model="tpm-tis">`) || !strings.Contains(d.xml, `<backend type="emulator" version="2.0">`) {
			t.Fatalf("domain has no tpm: %s", d.xml)
		}
		if got := g.volumesOf(name); !slices.Equal(got, []string{name}) {
			t.Fatalf("volumesOf = %v", got)
		}
	}
	if len(f.volumes) != 1 {
		t.Fatalf("volumes = %v", f.volumes)
	}
}

func TestURITransport(t *testing.T) {
	const pw = "hunter2secret"
	tests := []struct {
		uri  string
		want string
	}{
		{"", ""},
		{"qemu:///system", ""},
		{"qemu:///session", "qemu+unix:///session?socket=PATH"},
		{"qemu+unix:///session", "use qemu:///system"},
		{"qemu:///session?socket=", "use qemu:///system"},
		{"qemu+unix:///session?socket=/run/x", ""},
		{"qemu+unix:///system", ""},
		{"qemu+unix:///system?socket=/run/libvirt/libvirt-sock", ""},
		{"qemu+tcp://host/system", "only the local unix socket"},
		{"qemu://host/system", "only the local unix socket"},
		{"qemu+tls://host/system", "only the local unix socket"},
		{"qemu+ssh://host/system", "only the local unix socket"},
		{"qemu+libssh://host/system", "only the local unix socket"},
		{"qemu+tcp:///system", "only the local unix socket"},
		{"qemu+tls:///system", "only the local unix socket"},
		{"qemu+ssh:///system", "only the local unix socket"},
		{"qemu+libssh:///system", "only the local unix socket"},
		{"qemu+ext:///system?command=/bin/sh", "only the local unix socket"},
		{"qemu+unix://host/system", "only the local unix socket"},
		{"qemu+tcp://admin:" + pw + "@host/system", "qemu+tcp://admin:xxxxx@host/system"},
		{"test:///default", "only the local unix socket"},
		{"qemu+tcp://admin:" + pw + "@ho st:%zz/system", "not a valid URL"},
	}
	for _, tc := range tests {
		t.Run(tc.uri, func(t *testing.T) {
			c := baseConfig()
			c.URI = tc.uri
			err := c.normalize()
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), pw) {
				t.Fatalf("err=%v, want mention of %q and no password", err, tc.want)
			}
		})
	}
}

func TestNWFilterConfig(t *testing.T) {
	c := baseConfig()
	c.NWFilterParameters = map[string]string{"CTRL_IP_LEARNING": "dhcp"}
	if err := c.normalize(); err == nil || !strings.Contains(err.Error(), "nwfilter_parameters requires nwfilter") {
		t.Fatalf("err=%v", err)
	}
	c.NWFilter = "clean-traffic"
	if err := c.normalize(); err != nil {
		t.Fatal(err)
	}
	c.NWFilterParameters = map[string]string{"": "x"}
	if err := c.normalize(); err == nil || !strings.Contains(err.Error(), "names must not be empty") {
		t.Fatalf("err=%v", err)
	}
}

func TestInitChecksNWFilterExists(t *testing.T) {
	c := baseConfig()
	c.NWFilter = "clean-traffic"
	f := newFake()
	err := initWith(t, c, f)
	if err == nil || !f.closed || !strings.Contains(err.Error(), `nwfilter "clean-traffic"`) {
		t.Fatalf("err=%v closed=%v", err, f.closed)
	}
	f = newFake()
	f.nwfilters = map[string]bool{"clean-traffic": true}
	if err := initWith(t, c, f); err != nil {
		t.Fatal(err)
	}
	if err := initWith(t, baseConfig(), newFake()); err != nil {
		t.Fatalf("unset nwfilter must not be looked up: %v", err)
	}
}

func TestNWFilterReachesDomainXML(t *testing.T) {
	c := baseConfig()
	c.NWFilter = "clean-traffic"
	c.NWFilterParameters = map[string]string{"CTRL_IP_LEARNING": "dhcp"}
	f := newFake()
	f.nwfilters = map[string]bool{"clean-traffic": true}
	g := &InstanceGroup{Config: c, connect: func(string) (Client, error) { return f, nil }}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{ConnectorConfig: provider.ConnectorConfig{Username: "root", UseStaticCredentials: true}}); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("Increase = %d %v", n, err)
	}
	for _, d := range f.domains {
		if !strings.Contains(d.xml, `<filterref filter="clean-traffic">`) {
			t.Fatalf("no filterref: %s", d.xml)
		}
	}
}

// productionBackoff undoes TestMain's zero back-off for one test.
func productionBackoff(t *testing.T) {
	t.Helper()
	old := refusalBackoff
	refusalBackoff = 15 * time.Second
	t.Cleanup(func() { refusalBackoff = old })
}

func TestHeldRefusalDoesNotRunAdmitCommand(t *testing.T) {
	productionBackoff(t)
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	c := baseConfig()
	c.AdmitCommand = "echo x >> " + runs + "; false"
	c.LockFile = filepath.Join(dir, "lock")
	g, _ := newGroup(t, c, false)
	for i := range 4 {
		n, err := g.Increase(context.Background(), 1)
		if n != 0 || !errors.Is(err, errAdmissionRefused) || strings.Contains(err.Error(), "held for") != (i > 0) {
			t.Fatalf("Increase %d = %d, %v", i, n, err)
		}
	}
	if b, _ := os.ReadFile(runs); strings.Count(string(b), "x") != 1 {
		t.Fatalf("admit_command ran %q inside the window, want once", b)
	}
}

func TestNoFreeDeviceHoldsFlat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		productionBackoff(t)
		f := pciHost()
		g := startPool(t, f, devA)
		// refusedFor makes one refused attempt, checks that the next is made
		// only once the window has passed, and leaves the clock at its end.
		refusedFor := func(window time.Duration) {
			t.Helper()
			f.activeReads = 0
			if n, err := g.Increase(context.Background(), 1); n != 0 || !errors.Is(err, errNoDevice) || f.activeReads != 1 {
				t.Fatalf("Increase = %d, %v after %d device reads", n, err, f.activeReads)
			}
			time.Sleep(window - time.Nanosecond)
			if n, err := g.Increase(context.Background(), 1); n != 0 || !errors.Is(err, errNoDevice) || f.activeReads != 1 {
				t.Fatalf("not held for %s: Increase = %d, %v after %d device reads", window, n, err, f.activeReads)
			}
			time.Sleep(time.Nanosecond)
		}
		f.outside("lab", devA)
		for range 3 {
			refusedFor(refusalBackoff)
		}
		f.drop("lab")
		if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
			t.Fatalf("after the device came free: %d, %v", n, err)
		}
	})
}

func TestAdmitCommandRefusalHoldsFlat(t *testing.T) {
	productionBackoff(t)
	dir := t.TempDir()
	room := filepath.Join(dir, "room")
	c := baseConfig()
	c.AdmitCommand = "test -e " + room
	c.LockFile = filepath.Join(dir, "lock")
	g, _ := newGroup(t, c, false)
	for i := range 5 {
		if n, err := g.Increase(context.Background(), 1); n != 0 || !errors.Is(err, errAdmissionRefused) || strings.Contains(err.Error(), "held for") {
			t.Fatalf("refusal %d: %d, %v", i, n, err)
		}
		if left := time.Until(g.holdUntil); left > refusalBackoff || g.heldRefusal() == nil {
			t.Fatalf("refusal %d holds for %v, want %v", i, left, refusalBackoff)
		}
		g.holdUntil = time.Now() // the window passes
	}
	if err := os.WriteFile(room, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
		t.Fatalf("with room: %d, %v", n, err)
	}
}

func TestRefusalAfterCreateStillHolds(t *testing.T) {
	productionBackoff(t)
	dir := t.TempDir()
	c := baseConfig()
	// The first run admits, every later one refuses.
	c.AdmitCommand = `[ ! -f ` + filepath.Join(dir, "ran") + ` ] && touch ` + filepath.Join(dir, "ran")
	c.LockFile = filepath.Join(dir, "lock")
	g, _ := newGroup(t, c, false)
	if n, err := g.Increase(context.Background(), 2); n != 1 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if _, err := g.Increase(context.Background(), 1); !errors.Is(err, errAdmissionRefused) || !strings.Contains(err.Error(), "held for") {
		t.Fatalf("refusal after a create was not held: %v", err)
	}
}

func TestStuckHoldDoublesToCap(t *testing.T) {
	for _, stuck := range []error{errLockTimedOut, errAdmitKilled} {
		synctest.Test(t, func(t *testing.T) {
			productionBackoff(t)
			g, _ := newGroup(t, baseConfig(), false)
			for i, want := range []time.Duration{15, 30, 60, 120, 240, 300, 300} {
				g.holdRefusals(fmt.Errorf("wrapped: %w", stuck))
				if got := time.Until(g.holdUntil); got != want*time.Second {
					t.Fatalf("%v: window %d = %v, want %v", stuck, i, got, want*time.Second)
				}
			}
			if n, err := g.Increase(context.Background(), 1); n != 0 || err == nil {
				t.Fatalf("not held: %d, %v", n, err)
			}
			time.Sleep(refusalBackoffMax)
			if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
				t.Fatalf("after the hold: %d, %v", n, err)
			}
			g.holdRefusals(stuck)
			if got := time.Until(g.holdUntil); got != refusalBackoff {
				t.Fatalf("a create did not start the windows over: %v", got)
			}
		})
	}
}
