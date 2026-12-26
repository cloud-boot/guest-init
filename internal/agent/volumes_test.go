package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
)

const volumeDoc = `#guest-init
volume "data" {
  size   = "1G"
  mount  = "/data"
  format = true
}
file "/data/x" { content = "hello" }
`

type fakeVolumes struct {
	seen [][]config.Volume
	err  error
}

func (f *fakeVolumes) Apply(_ context.Context, vols []config.Volume) ([]string, error) {
	f.seen = append(f.seen, vols)
	if f.err != nil {
		return []string{vols[0].Mount}, f.err
	}
	return nil, nil
}

func TestVolumesAreMountedAtEveryBoot(t *testing.T) {
	e, v := setup(t), &fakeVolumes{}
	e.a.Volumes = v
	for boot := range 3 {
		if err := e.a.Apply(context.Background(), data("i-vol", volumeDoc)); err != nil {
			t.Fatal(boot, err)
		}
	}
	if len(v.seen) != 3 {
		t.Fatal(len(v.seen))
	}
	for _, got := range v.seen {
		if len(got) != 1 || got[0].Mount != "/data" || got[0].Size != 1<<30 || !got[0].Format {
			t.Fatalf("%+v", got)
		}
	}
	if !strings.Contains(e.out.String(), "config: already done") {
		t.Fatal(e.out.String())
	}
}

func TestFailedVolumeKeepsTheRestAndWritesNoFileUnderIt(t *testing.T) {
	e := setup(t)
	e.a.Volumes = &fakeVolumes{err: errors.New("no disk")}
	err := e.a.Apply(context.Background(), data("i-vol", volumeDoc))
	if err == nil || !strings.Contains(err.Error(), "volumes: no disk") || !strings.Contains(err.Error(), "not mounted") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "data/x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("written under the mount point of a failed volume", err)
	}
	for _, p := range []string{"etc/myname", "home/openbsd/.ssh/authorized_keys"} {
		if _, err := os.Stat(filepath.Join(e.dir, p)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVolumesUnsupportedPlatform(t *testing.T) {
	e := setup(t)
	err := e.a.Apply(context.Background(), data("i-vol", volumeDoc))
	if err == nil || !strings.Contains(err.Error(), "only supported on OpenBSD") || !strings.Contains(err.Error(), "not mounted") {
		t.Fatal(err)
	}
}

func TestVolumeRecordIsCheckedAgain(t *testing.T) {
	e, v := setup(t), &fakeVolumes{}
	e.a.Volumes = v
	if err := e.a.Apply(context.Background(), data("i-vol", volumeDoc)); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(e.dir, "var/lib/guest-init/i-vol/volumes.json")
	for _, bad := range []string{`[{"Name":"data","Size":1073741824,"Mount":"/etc"}]`, `{`} {
		if err := os.WriteFile(rec, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		v.seen = nil
		err := e.a.Apply(context.Background(), data("i-vol", volumeDoc))
		if err == nil || !strings.Contains(err.Error(), "volumes: record") || len(v.seen) != 0 {
			t.Fatal(bad, err, v.seen)
		}
	}
	os.Remove(rec)
	os.Mkdir(rec, 0o700)
	if err := e.a.Apply(context.Background(), data("i-vol", volumeDoc)); err == nil {
		t.Fatal("a record that cannot be written is reported")
	}
}

// returns fails the test if f panics where it must return an error.
func returns(t *testing.T, f func() error) (err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatal("panicked instead of returning an error:", r)
		}
	}()
	return f()
}

func TestVolumeErrorsAreReturned(t *testing.T) {
	e := setup(t)
	rec := filepath.Join(e.dir, "var/lib/guest-init/i-vol/volumes.json")
	if err := os.MkdirAll(rec, 0o700); err != nil {
		t.Fatal(err)
	}
	record := func() error {
		_, err := e.a.recordedVolumes("i-vol")
		return err
	}
	// A record that cannot be read is that error, not one about its content.
	var syntax *json.SyntaxError
	if err := returns(t, record); err == nil || errors.As(err, &syntax) {
		t.Fatal("unreadable record:", err)
	}
	if err := os.Remove(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec, []byte(`[{"Name":"data","Size":1073741824,"Mount":"/etc"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := returns(t, record); err == nil {
		t.Fatal("a record mounting over /etc is accepted")
	}
	var failed []string
	err := returns(t, func() (err error) {
		failed, err = e.a.applyVolumes(context.Background(), []config.Volume{{Mount: "/data"}})
		return err
	})
	if err == nil || !slices.Equal(failed, []string{"/data"}) {
		t.Fatal("no applier:", failed, err)
	}
	if err := returns(t, func() error { _, err := e.a.lookup("nobody-here"); return err }); err == nil {
		t.Fatal("unknown account accepted")
	}
}

func TestUnder(t *testing.T) {
	dirs := []string{"/data"}
	for p, want := range map[string]bool{"/data": true, "/data/a": true, "data/a": true, "/x/../data/a": true, "/database": false, "/d": false} {
		if _, got := under(p, dirs); got != want {
			t.Error(p, got)
		}
	}
}

func TestAccountIDs(t *testing.T) {
	e := setup(t)
	uid, gid, err := e.a.AccountIDs("openbsd")
	if err != nil || !slices.Equal([]int{uid, gid}, []int{1000, 1000}) {
		t.Fatal(uid, gid, err)
	}
	if _, _, err := e.a.AccountIDs("nobody-here"); err == nil {
		t.Fatal("unknown account accepted")
	}
}
