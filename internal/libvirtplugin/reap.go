package libvirtplugin

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"

	"github.com/hashicorp/go-hclog"
)

// reapMargin is how many seconds past its expiry a lease is left alone, so
// that a claim made just before the expiry shows in the domain list.
const reapMargin = 60

// Reap is the reap subcommand: it removes every VM on the connection, under
// any name_prefix, whose lease ran out and whose daemon is gone.
func Reap(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("reap", flag.ExitOnError)
	uri := fs.String("uri", defaultURI, "local libvirt URI")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; usage: reap [-uri URI]", fs.Arg(0))
	}
	if err := checkLocalURI(*uri); err != nil {
		return fmt.Errorf("-uri: %w", err)
	}
	client, err := dialLibvirt(*uri)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return reap(ctx, client, out)
}

// reap prints a line for each VM it removes or finds without a lease, and
// returns an error for those it could not judge or remove.
func reap(ctx context.Context, client Client, out io.Writer) error {
	// The clock is read before the domains: a claim landing between the two
	// reads is then seen, not judged by the lease it replaced.
	now, err := uptime()
	if err != nil {
		return err
	}
	docs, err := client.ActiveDomainsXML(ctx)
	if err != nil {
		return fmt.Errorf("listing active domains: %w", err)
	}
	var errs []error
	for _, doc := range docs {
		d, err := parseDomainXML(doc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if d.Prefix == "" {
			continue
		}
		if d.LeaseErr != nil {
			errs = append(errs, fmt.Errorf("left %s: %w", d.Name, d.LeaseErr))
			continue
		}
		if d.Lease == nil {
			_, _ = fmt.Fprintf(out, "left %s: it has no lease\n", d.Name)
			continue
		}
		// The margin comes off the clock because adding it to an expiry can
		// overflow.
		if now-reapMargin < d.Lease.Expires {
			continue
		}
		gone, err := d.Lease.Daemon.gone()
		if err != nil {
			errs = append(errs, fmt.Errorf("left %s, whose lease ran out: %w", d.Name, err))
			continue
		}
		if !gone {
			continue
		}
		removed, err := reapDomain(ctx, client, d)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if removed {
			_, _ = fmt.Fprintf(out, "removed %s: its lease ran out %d s ago and its daemon, pid %d, is gone\n", d.Name, now-d.Lease.Expires, d.Lease.Daemon.PID)
		}
	}
	return errors.Join(errs...)
}

// reapDomain removes a leftover and its volumes, unless its daemon renewed the
// lease after d was read and only then died.
func reapDomain(ctx context.Context, client Client, d DomainInfo) (bool, error) {
	fresh, err := client.ListDomains(ctx, d.Name)
	if err != nil {
		return false, fmt.Errorf("rereading the lease of %s: %w", d.Name, err)
	}
	if !slices.ContainsFunc(fresh, func(f DomainInfo) bool {
		return f.Name == d.Name && f.Lease != nil && *f.Lease == *d.Lease
	}) {
		return false, nil
	}
	g := &InstanceGroup{client: client, log: hclog.NewNullLogger(), Config: Config{
		PoolName: d.Lease.Pool, NamePrefix: d.Prefix,
		// Any name makes Decrease look for an NVRAM volume too.
		NVRAMTemplate: "unknown",
	}}
	_, err = g.Decrease(ctx, []string{d.Name})
	return err == nil, err
}
