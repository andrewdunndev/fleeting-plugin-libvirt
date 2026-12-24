package libvirtplugin

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDocumentedKeysAreConfigKeys(t *testing.T) {
	var documented, keys []string
	for _, row := range regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\|").FindAllStringSubmatch(readRepoFile(t, "docs/configuration.md"), -1) {
		documented = append(documented, row[1])
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[Config]()) {
		if tag := f.Tag.Get("json"); tag != "" {
			keys = append(keys, tag)
		}
	}
	slices.Sort(documented)
	slices.Sort(keys)
	if !slices.Equal(documented, keys) {
		t.Fatalf("docs/configuration.md has rows for\n%v, want one for each Config key\n%v", documented, keys)
	}
}

// The quick start promises the image that the VM suite boots.
func TestQuickStartImageIsTheTestedOne(t *testing.T) {
	readme := readRepoFile(t, "README.md")
	pins := regexp.MustCompile(`(?m)^image(?:_sha256)?=(\S+)$`).FindAllStringSubmatch(readRepoFile(t, "scripts/vm-suite.sh"), -1)
	if len(pins) != 2 {
		t.Fatalf("found %d pins in scripts/vm-suite.sh, want the image and its sum", len(pins))
	}
	for _, pin := range pins {
		if !strings.Contains(readme, pin[1]) {
			t.Errorf("README.md does not name %s, which scripts/vm-suite.sh boots", pin[1])
		}
	}
}
