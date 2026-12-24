package libvirtplugin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// defaultPartition is where libvirt starts a domain that names no partition.
const defaultPartition = "/machine"

var meminfoPath = "/proc/meminfo"

var errNoMemory = errors.New("not enough memory")

// normalizeMemory applies the overhead default and refuses limits that could
// not hold or that no instance of this entry could ever meet.
func (c *Config) normalizeMemory() error {
	if c.MemoryOverheadMiB == 0 {
		c.MemoryOverheadMiB = defaultMemoryOverheadMiB
	}
	if c.LockFile == "" {
		switch {
		case len(c.MemoryBudgetMiB) > 0:
			return errors.New("plugin_config.memory_budget_mib requires lock_file: the lock spans the memory check and the VM start")
		case c.ReservedHostMemoryMiB > 0:
			return errors.New("plugin_config.reserved_host_memory_mib requires lock_file: the lock spans the memory check and the VM start")
		}
	}
	partition := cmp.Or(c.ResourcePartition, defaultPartition)
	need := c.MemoryMiB + c.MemoryOverheadMiB
	for _, p := range slices.Sorted(maps.Keys(c.MemoryBudgetMiB)) {
		if p == "" {
			return errors.New(`plugin_config.memory_budget_mib has an empty partition name; write "/" for a cap on the whole host`)
		}
		if !inPartition(partition, p) {
			return fmt.Errorf("plugin_config.memory_budget_mib names %q, but instances start in %s; name only resource_partition and the partitions above it", p, partition)
		}
		if budget := c.MemoryBudgetMiB[p]; need > budget {
			return fmt.Errorf("plugin_config.memory_budget_mib gives %s %d MiB, but one instance needs %d MiB with memory_overhead_mib; raise the budget or lower memory_mib", p, budget, need)
		}
	}
	return nil
}

// inPartition reports whether partition is parent or below it, by whole path
// elements.
func inPartition(partition, parent string) bool {
	return strings.HasPrefix(partition+"/", strings.TrimSuffix(parent, "/")+"/")
}

// admitMemory refuses an instance that would not fit memory_budget_mib or
// reserved_host_memory_mib. Every active domain counts, ours or not. The reads
// run in this order so that a domain that ends, or touches more memory,
// between them can only make the check stricter.
func (g *InstanceGroup) admitMemory(ctx context.Context, name string) error {
	var resident map[string]uint64
	var err error
	if g.ReservedHostMemoryMiB > 0 {
		if resident, err = g.client.ResidentMemory(ctx); err != nil {
			return fmt.Errorf("memory check for %s: reading resident memory: %w", name, err)
		}
	}
	docs, err := g.client.ActiveDomainsXML(ctx)
	if err != nil {
		return fmt.Errorf("memory check for %s: listing active domains: %w", name, err)
	}
	charged := map[string]int{}
	untouched := 0
	for _, doc := range docs {
		d, err := parseDomainMemory(doc)
		if err != nil {
			return fmt.Errorf("memory check for %s: %w", name, err)
		}
		for p := range g.MemoryBudgetMiB {
			if inPartition(d.Partition, p) {
				charged[p] += d.MemoryMiB + g.MemoryOverheadMiB
			}
		}
		untouched += max(0, d.MemoryMiB-int(resident[d.Name]>>10))
	}

	need := g.MemoryMiB + g.MemoryOverheadMiB
	for _, p := range slices.Sorted(maps.Keys(g.MemoryBudgetMiB)) {
		if budget := g.MemoryBudgetMiB[p]; charged[p]+need > budget {
			return fmt.Errorf("%w for %s: %w: %s has %d MiB charged and this instance needs %d MiB, over its memory_budget_mib of %d", errAdmissionRefused, name, errNoMemory, p, charged[p], need, budget)
		}
	}
	if g.ReservedHostMemoryMiB == 0 {
		return nil
	}
	available, err := memAvailableMiB()
	if err != nil {
		return fmt.Errorf("memory check for %s: %w", name, err)
	}
	if available-untouched < g.MemoryMiB+g.ReservedHostMemoryMiB {
		return fmt.Errorf("%w for %s: %w: the host has %d MiB available, of which running VMs may still touch %d MiB, and this instance needs %d MiB besides reserved_host_memory_mib of %d", errAdmissionRefused, name, errNoMemory, available, untouched, g.MemoryMiB, g.ReservedHostMemoryMiB)
	}
	return nil
}

func memAvailableMiB() (int, error) {
	b, err := os.ReadFile(meminfoPath)
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(b)) {
		var kib int
		if n, _ := fmt.Sscanf(line, "MemAvailable: %d kB", &kib); n == 1 {
			return kib >> 10, nil
		}
	}
	return 0, fmt.Errorf("%s has no MemAvailable line", meminfoPath)
}
