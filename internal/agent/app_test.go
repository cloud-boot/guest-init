package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
)

type fakeApps struct {
	names []string
	err   error
	after func()
}

func (f *fakeApps) RunApps(_ context.Context, c *config.Config) error {
	for _, a := range c.Apps {
		f.names = append(f.names, a.Name)
	}
	if f.after != nil {
		f.after()
	}
	return f.err
}

var appUserData = `#guest-init
run = [["first"]]
app "web" {
  image   = "reg.example/demo/app@sha256:` + strings.Repeat("0", 64) + `"
  runtime = "wasm"
}
`

func TestAppsRunAfterCommands(t *testing.T) {
	e := setup(t)
	apps := &fakeApps{after: func() {
		if e.run.count("first") != 1 {
			t.Error("the apps ran before the commands")
		}
	}}
	e.a.Apps = apps
	if err := e.a.Apply(context.Background(), data("id-1", appUserData)); err != nil {
		t.Fatal(err)
	}
	if len(apps.names) != 1 || apps.names[0] != "web" {
		t.Fatalf("ran %v", apps.names)
	}
}

func TestAFailedAppFailsTheConfiguration(t *testing.T) {
	e := setup(t)
	e.a.Apps = &fakeApps{err: errors.New("no such image")}
	err := e.a.Apply(context.Background(), data("id-1", appUserData))
	if err == nil || !strings.Contains(err.Error(), "no such image") {
		t.Fatalf("got %v", err)
	}
}

func TestAppsNotExecutedWithoutARunner(t *testing.T) {
	e := setup(t)
	if err := e.a.Apply(context.Background(), data("id-1", appUserData)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "app web: (not executed") {
		t.Fatalf("out %q", e.out.String())
	}
}

func TestNoAppNoRunner(t *testing.T) {
	e := setup(t)
	apps := &fakeApps{after: func() { t.Error("called without an app block") }}
	e.a.Apps = apps
	if err := e.a.Apply(context.Background(), data("id-1", "#guest-init\n")); err != nil {
		t.Fatal(err)
	}
}
