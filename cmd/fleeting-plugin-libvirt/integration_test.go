package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/dunn.dev/fleeting-plugin-libvirt/internal/libvirtplugin"
	"gitlab.com/gitlab-org/fleeting/fleeting/connector"
	"gitlab.com/gitlab-org/fleeting/fleeting/integration"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// TestProvisioning runs fleeting's provider integration harness against a real
// libvirt host. It skips unless FLEETING_LIBVIRT_BASE_VOLUME is set.
func TestProvisioning(t *testing.T) {
	baseVolume := os.Getenv("FLEETING_LIBVIRT_BASE_VOLUME")
	if baseVolume == "" {
		t.Skip("FLEETING_LIBVIRT_BASE_VOLUME is not set")
	}

	pluginConfig := map[string]any{
		"base_volume_name": baseVolume,
		"pool_name":        envOr("FLEETING_LIBVIRT_POOL", "images"),
		"name_prefix":      envOr("FLEETING_LIBVIRT_NAME_PREFIX", "itest-"),
		"network_name":     envOr("FLEETING_LIBVIRT_NETWORK", "default"),
		"firmware":         "bios",
	}
	if uri := os.Getenv("FLEETING_LIBVIRT_URI"); uri != "" {
		pluginConfig["uri"] = uri
	}

	t.Cleanup(func() {
		if t.Failed() {
			removeLeftovers(t, pluginConfig)
		}
	})

	pluginPath := integration.BuildPluginBinary(t, ".", "fleeting-plugin-libvirt")

	integration.TestProvisioning(t, pluginPath, integration.Config{
		PluginConfig: pluginConfig,
		ConnectorConfig: provider.ConnectorConfig{
			Username: envOr("FLEETING_LIBVIRT_SSH_USERNAME", "root"),
			Timeout:  10 * time.Minute,
		},
		MaxInstances: 3,
	})
}

// probe runs in the guest as root. It pings the host from the guest's own
// address, then from one that DHCP never gave it, and reads the TPM's version.
const probe = `
set -- $SSH_CONNECTION
answers() { ping -q -c 3 -W 2 "$@" >/dev/null && echo yes || echo no; }
own=$(answers "$1")
dev=$(ip -o route get "$1" | sed -E 's/.* dev ([^ ]+).*/\1/')
ip address add "$SPOOFED/32" dev "$dev" || exit 1
echo "own=$own spoofed=$(answers -I "$SPOOFED" "$1") tpm=$(cat /sys/class/tpm/tpm0/tpm_version_major || echo none)"
`

// TestFilterAndTPM boots one VM behind libvirt's clean-traffic filter and one
// with a TPM. Each is the other's control: a false address must get an answer
// without the filter, and there must be no TPM where none was asked for. It
// skips unless the environment names the base volume, the network's DHCP server
// and an address in its subnet that DHCP never gives out.
func TestFilterAndTPM(t *testing.T) {
	baseVolume := os.Getenv("FLEETING_LIBVIRT_BASE_VOLUME")
	dhcpServer := os.Getenv("FLEETING_LIBVIRT_DHCP_SERVER")
	spoofed := os.Getenv("FLEETING_LIBVIRT_SPOOFED_ADDRESS")
	if baseVolume == "" || dhcpServer == "" || spoofed == "" {
		t.Skip("FLEETING_LIBVIRT_BASE_VOLUME, FLEETING_LIBVIRT_DHCP_SERVER or FLEETING_LIBVIRT_SPOOFED_ADDRESS is not set")
	}

	for _, tc := range []struct {
		name   string
		config map[string]any
		want   string
	}{
		{"filter", map[string]any{
			"nwfilter":            "clean-traffic",
			"nwfilter_parameters": map[string]string{"CTRL_IP_LEARNING": "dhcp", "DHCPSERVER": dhcpServer},
		}, "own=yes spoofed=no tpm=none"},
		{"tpm", map[string]any{"tpm": true}, "own=yes spoofed=yes tpm=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()

			pluginConfig := map[string]any{
				"base_volume_name": baseVolume,
				"pool_name":        envOr("FLEETING_LIBVIRT_POOL", "images"),
				"name_prefix":      "itest-" + tc.name + "-",
				"network_name":     envOr("FLEETING_LIBVIRT_NETWORK", "default"),
				"firmware":         "bios",
				"memory_mib":       768,
			}
			maps.Copy(pluginConfig, tc.config)
			raw, err := json.Marshal(pluginConfig)
			if err != nil {
				t.Fatal(err)
			}
			g := &libvirtplugin.InstanceGroup{}
			if err := json.Unmarshal(raw, g); err != nil {
				t.Fatal(err)
			}
			settings := provider.Settings{ConnectorConfig: provider.ConnectorConfig{Username: "root", Timeout: time.Minute}}
			if _, err := g.Init(ctx, hclog.NewNullLogger(), settings); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { removeInstances(t, g) })
			if _, err := g.Increase(ctx, 1); err != nil {
				t.Fatal(err)
			}
			var name string
			if err := g.Update(ctx, func(instance string, _ provider.State) { name = instance }); err != nil {
				t.Fatal(err)
			}
			info, err := g.ConnectInfo(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			err = connector.Run(ctx, info, connector.ConnectorOptions{RunOptions: connector.RunOptions{
				Command: "SPOOFED=" + spoofed + probe,
				Stdout:  &stdout,
				Stderr:  &stderr,
			}})
			if got := strings.TrimSpace(stdout.String()); err != nil || got != tc.want {
				t.Fatalf("the guest says %q, want %q (%v)\n%s", got, tc.want, err, &stderr)
			}
		})
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// removeLeftovers drives the plugin itself to delete what a failed run left
// under the name prefix: Update lists the instances and sweeps orphan volumes,
// Decrease removes each instance with its volumes.
func removeLeftovers(t *testing.T, pluginConfig map[string]any) {
	t.Helper()
	ctx := context.Background()

	raw, err := json.Marshal(pluginConfig)
	if err != nil {
		t.Errorf("cleanup: encoding plugin config: %v", err)
		return
	}
	g := &libvirtplugin.InstanceGroup{}
	if err := json.Unmarshal(raw, g); err != nil {
		t.Errorf("cleanup: decoding plugin config: %v", err)
		return
	}
	if _, err := g.Init(ctx, hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Logf("cleanup skipped, init: %v", err)
		return
	}
	removeInstances(t, g)
}

// removeInstances deletes every instance of g and shuts it down.
func removeInstances(t *testing.T, g *libvirtplugin.InstanceGroup) {
	t.Helper()
	ctx := context.Background()
	defer func() {
		if err := g.Shutdown(ctx); err != nil {
			t.Errorf("cleanup: shutdown: %v", err)
		}
	}()

	var names []string
	if err := g.Update(ctx, func(instance string, _ provider.State) {
		names = append(names, instance)
	}); err != nil {
		t.Errorf("cleanup: listing leftovers: %v", err)
		return
	}
	removed, err := g.Decrease(ctx, names)
	if err != nil {
		t.Errorf("cleanup: removing %v: %v", names, err)
	}
	t.Logf("cleanup: removed instances %v", removed)
}
