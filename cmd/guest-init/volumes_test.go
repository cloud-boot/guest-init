package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/agent"
	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/platform"
	"github.com/cloud-boot/guest-init/internal/volume"
)

func TestVolumesApplier(t *testing.T) {
	var out bytes.Buffer
	a := &agent.Agent{}

	if got := volumes(platform.Platform{Name: "linux"}, true, a, &out); got != nil {
		t.Errorf("linux: got %T, want none", got)
	}

	dry := volumes(platform.Platform{Name: "openbsd"}, false, a, &out)
	failed, err := dry.Apply(context.Background(), []config.Volume{{Name: "data", Mount: "/data", Format: true}})
	if err != nil || len(failed) != 0 {
		t.Fatalf("dry run: %v %v", failed, err)
	}
	if s := out.String(); !strings.Contains(s, "not executed") || !strings.Contains(s, "/data") {
		t.Errorf("dry run printed %q", s)
	}

	live, ok := volumes(platform.Platform{Name: "openbsd"}, true, a, &out).(*volume.Manager)
	if !ok {
		t.Fatal("live OpenBSD: no volume manager")
	}
	if _, ok := live.Exec.(volume.SystemExec); !ok || live.Root != "" || live.DiskPrefix != "" || live.TrustedUID != 0 || live.Owner == nil {
		t.Errorf("live manager %+v", live)
	}
	out.Reset()
	live.Logf("volume %s", "x")
	if got := out.String(); got != "guest-init: volume x\n" {
		t.Errorf("log line %q", got)
	}
}
