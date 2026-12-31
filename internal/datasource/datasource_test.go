package datasource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloud-boot/guest-init/internal/netdata"
	fat32 "github.com/go-filesystems/fat32"
	"github.com/go-filesystems/iso9660"
)

const meta = `{"uuid":"4e0e2c4a-1111-2222-3333-444455556666","hostname":"vm1.novalocal","name":"vm1",
"public_keys":{"mykey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl a@b"},
"availability_zone":"nova","launch_index":0,"project_id":"p","meta":{"k":"v"},"unknown":[1,2]}`

func fast(url string) *MetadataService {
	return &MetadataService{BaseURL: url, Retries: 3, Backoff: time.Millisecond, Timeout: time.Second,
		sleep: func(context.Context, time.Duration) error { return nil }}
}

func service(t *testing.T, userData func(http.ResponseWriter, *http.Request)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/openstack", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "2012-08-10\n2018-08-27\n2020-01-01\nlatest\n")
	})
	mux.HandleFunc("/openstack/2018-08-27/meta_data.json", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, meta) })
	mux.HandleFunc("/openstack/2018-08-27/user_data", userData)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestMetadataService(t *testing.T) {
	s := service(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "#!/bin/sh\necho hi\n") })
	d, err := fast(s.URL).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d.InstanceID() != "4e0e2c4a-1111-2222-3333-444455556666" || d.Version != "2018-08-27" {
		t.Errorf("%+v", d)
	}
	if d.Meta.Hostname != "vm1.novalocal" || len(d.Meta.PublicKeys) != 1 || !strings.HasPrefix(string(d.UserData), "#!") {
		t.Errorf("%+v", d)
	}
}

func TestMissingUserDataIsNone(t *testing.T) {
	s := service(t, http.NotFound)
	d, err := fast(s.URL).Fetch(context.Background())
	if err != nil || len(d.UserData) != 0 {
		t.Fatalf("%v %+v", err, d)
	}
}

// network_data.json is optional, and failing to get it must not lose the
// user_data and keys: the error travels to the network step.
func TestNetworkData(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		err        bool
	}{
		{"served", `{"links":[]}`, http.StatusOK, false},
		{"absent", "", http.StatusNotFound, false},
		{"failing", "", http.StatusInternalServerError, true},
		{"too large", strings.Repeat(" ", netdata.MaxBody+1), http.StatusOK, true},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("/openstack", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "2018-08-27\n") })
		mux.HandleFunc("/openstack/2018-08-27/meta_data.json", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, meta) })
		mux.HandleFunc("/openstack/2018-08-27/user_data", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "#!/bin/sh\n") })
		mux.HandleFunc("/openstack/2018-08-27/network_data.json", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			fmt.Fprint(w, c.body)
		})
		s := httptest.NewServer(mux)
		d, err := fast(s.URL).Fetch(context.Background())
		s.Close()
		if err != nil || len(d.UserData) == 0 {
			t.Fatalf("%s: %v", c.name, err)
		}
		want := ""
		if c.status == http.StatusOK && !c.err {
			want = c.body
		}
		if (d.NetworkErr != nil) != c.err || string(d.NetworkData) != want {
			t.Errorf("%s: %q %v", c.name, d.NetworkData, d.NetworkErr)
		}
	}
}

func TestRetriesOn5xx(t *testing.T) {
	var n atomic.Int32
	s := service(t, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) < 3 {
			http.Error(w, "boom", 503)
			return
		}
		fmt.Fprint(w, "#!/bin/sh\n")
	})
	d, err := fast(s.URL).Fetch(context.Background())
	if err != nil || n.Load() != 3 || len(d.UserData) == 0 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
}

func TestGivesUpAfterRetries(t *testing.T) {
	var n atomic.Int32
	s := service(t, func(w http.ResponseWriter, _ *http.Request) { n.Add(1); http.Error(w, "boom", 500) })
	if _, err := fast(s.URL).Fetch(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if n.Load() != 4 {
		t.Errorf("attempts = %d, want 1+3", n.Load())
	}
}

func TestRedirectRefused(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, meta) }))
	defer evil.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+r.URL.Path, http.StatusFound)
	}))
	defer s.Close()
	if _, err := fast(s.URL).Fetch(context.Background()); err == nil {
		t.Fatal("followed a redirect")
	}
}

func TestUserDataCap(t *testing.T) {
	s := service(t, func(w http.ResponseWriter, _ *http.Request) { w.Write(bytes.Repeat([]byte("a"), MaxUserData+1)) })
	if _, err := fast(s.URL).Fetch(context.Background()); err == nil {
		t.Fatal("oversized user_data accepted")
	}
}

func TestBadBaseURL(t *testing.T) {
	for _, u := range []string{"file:///etc", "ftp://x", "http://"} {
		if _, err := fast(u).Fetch(context.Background()); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestBadInstanceIDRefused(t *testing.T) {
	for _, id := range []string{"", "../x", "a/b", ".hidden", strings.Repeat("a", 129)} {
		if ValidInstanceID(id) {
			t.Errorf("%q accepted", id)
		}
	}
	if _, err := ParseMeta([]byte(`{"uuid":"../../x"}`)); err == nil {
		t.Error("ParseMeta accepted a traversal id")
	}
}

func TestCandidates(t *testing.T) {
	got := candidates([]string{"2012-08-10", "2020-01-01", "2018-08-27", "2009-04-04", "latest", "../x"})
	if len(got) == 0 || got[0] != "2018-08-27" {
		t.Fatalf("%v", got)
	}
}

func writeTree(t *testing.T, dir string, version string) {
	t.Helper()
	p := filepath.Join(dir, "openstack", version)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "meta_data.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "user_data"), []byte("#cloud-config\nhostname: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConfigDriveDir(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, "2018-08-27")
	writeTree(t, dir, "latest")
	d, err := (&ConfigDrive{Dir: dir}).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d.InstanceID() == "" || !strings.HasPrefix(string(d.UserData), "#cloud-config") {
		t.Errorf("%+v", d)
	}
}

func TestConfigDriveDirSymlinkEscape(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	writeTree(t, out, "2018-08-27")
	if err := os.Symlink(filepath.Join(out, "openstack"), filepath.Join(dir, "openstack")); err != nil {
		t.Skip(err)
	}
	if _, err := (&ConfigDrive{Dir: dir}).Fetch(context.Background()); err == nil {
		t.Fatal("read through an escaping symlink")
	}
}

type memAt struct{ b []byte }

func (m *memAt) WriteAt(p []byte, off int64) (int, error) {
	if need := int(off) + len(p); need > len(m.b) {
		m.b = append(m.b, make([]byte, need-len(m.b))...)
	}
	return copy(m.b[off:], p), nil
}

func isoImage(t testing.TB, label string) []byte {
	t.Helper()
	b := iso9660.NewBuilder(label)
	if err := b.AddDir("/openstack"); err != nil {
		t.Fatal(err)
	}
	if err := b.AddDir("/openstack/latest"); err != nil {
		t.Fatal(err)
	}
	if err := b.AddFile("/openstack/latest/meta_data.json", []byte(meta)); err != nil {
		t.Fatal(err)
	}
	if err := b.AddFile("/openstack/latest/user_data", []byte("#!/bin/sh\necho iso\n")); err != nil {
		t.Fatal(err)
	}
	m := &memAt{}
	if err := b.WriteTo(m); err != nil {
		t.Fatal(err)
	}
	return m.b
}

// testdata/config-2-joliet.iso was mastered with
// hdiutil makehybrid -iso -joliet -default-volume-name config-2: a real
// long-name layout, which the pure-Go builder cannot produce (8.3 names).
func TestConfigDriveISOJoliet(t *testing.T) {
	img, err := os.ReadFile("testdata/config-2-joliet.iso")
	if err != nil {
		t.Fatal(err)
	}
	d, err := OpenImage(context.Background(), "iso", bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if d.InstanceID() != "4e0e2c4a-1111-2222-3333-444455556666" || !strings.Contains(string(d.UserData), "echo iso") {
		t.Errorf("%+v", d)
	}
}

// The pure-Go builder truncates names to 8 characters, so only the volume
// label is exercised here; the layout itself is covered by the Joliet image.
func TestConfigDriveISOLabelOnly(t *testing.T) {
	img := isoImage(t, "config-2")
	if _, err := OpenImage(context.Background(), "iso", bytes.NewReader(img), int64(len(img))); errors.Is(err, errNoDrive) {
		t.Fatalf("label config-2 refused: %v", err)
	}
}

func TestConfigDriveISOWrongLabel(t *testing.T) {
	img := isoImage(t, "OTHER")
	if _, err := OpenImage(context.Background(), "iso", bytes.NewReader(img), int64(len(img))); !errors.Is(err, errNoDrive) {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigDriveFAT(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.img")
	f, err := fat32.Format(path, 64<<20, fat32.FormatConfig{Label: "config-2"})
	if err != nil {
		t.Skipf("fat32.Format: %v", err)
	}
	for _, d := range []string{"/openstack", "/openstack/latest"} {
		if err := f.MkDir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.WriteFile("/openstack/latest/meta_data.json", []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/openstack/latest/user_data", []byte("#!/bin/sh\necho fat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := (&ConfigDrive{Devices: []string{filepath.Join(filepath.Dir(path), "absent"), path}}).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(d.UserData), "echo fat") {
		t.Errorf("%+v", d)
	}
}

func TestConfigDriveNoDevice(t *testing.T) {
	if _, err := (&ConfigDrive{Devices: []string{"/nonexistent/x"}}).Fetch(context.Background()); err == nil {
		t.Fatal("no error")
	}
}

func FuzzParseMeta(f *testing.F) {
	f.Add([]byte(meta))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"uuid":"a","public_keys":null,"keys":[{"name":"k","type":"ssh","data":"x"}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ParseMeta(b)
		if err == nil && !ValidInstanceID(m.UUID) {
			t.Fatalf("unsafe id accepted: %q", m.UUID)
		}
	})
}

func FuzzOpenImage(f *testing.F) {
	img := isoImage(f, "config-2")
	f.Add(img)
	f.Add(img[:len(img)/2])
	f.Add([]byte("not an image"))
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := OpenImage(context.Background(), "fuzz", bytes.NewReader(b), int64(len(b)))
		if err == nil && !ValidInstanceID(d.InstanceID()) {
			t.Fatalf("unsafe id accepted: %q", d.InstanceID())
		}
	})
}
