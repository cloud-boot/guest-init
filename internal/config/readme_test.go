package config

import (
	"os"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/datasource"
)

// The volume example of the README is a document the schema accepts.
func TestReadmeVolumeExample(t *testing.T) {
	b, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(strings.ReplaceAll(string(b), "\r\n", "\n"), "## Data volumes (OpenBSD)")
	if ok {
		_, rest, ok = strings.Cut(rest, "```hcl\n")
	}
	doc, _, closed := strings.Cut(rest, "```")
	if !ok || !closed {
		t.Fatal("no volume example in the README")
	}
	c, err := Parse([]byte(doc), &datasource.Data{})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Volumes) != 1 || c.Volumes[0].Size != 100<<30 {
		t.Fatalf("volumes %+v", c.Volumes)
	}
}
