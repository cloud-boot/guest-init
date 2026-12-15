package cloudconfig

import (
	"strings"
	"testing"
)

const goodKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl user@host"

func TestParseGood(t *testing.T) {
	in := "#cloud-config\nhostname: web1\nusers:\n  - name: openbsd\n    ssh_authorized_keys:\n      - " + goodKey +
		"\nwrite_files:\n  - path: /etc/motd\n    content: hello\n    permissions: '0600'\n  - path: /etc/b\n    encoding: b64\n    content: aGk=\nruncmd:\n  - echo hi\n  - [touch, /x]\n"
	c, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if c.Hostname != "web1" || len(c.Users) != 1 || len(c.WriteFiles) != 2 || len(c.RunCmd) != 2 {
		t.Fatalf("%+v", c)
	}
	if c.WriteFiles[0].Perm != 0o600 || string(c.WriteFiles[1].Data) != "hi" {
		t.Errorf("write_files: %+v", c.WriteFiles)
	}
	if c.RunCmd[0].Shell != "echo hi" || c.RunCmd[1].Shell != "" || c.RunCmd[1].Argv[0] != "touch" {
		t.Errorf("runcmd: %+v", c.RunCmd)
	}
}

func TestParseRefusals(t *testing.T) {
	cases := map[string]string{
		"no header":       "hostname: a\n",
		"unknown key":     "#cloud-config\npackages: [vim]\n",
		"unknown nested":  "#cloud-config\nusers:\n  - name: a\n    sudo: ALL\n",
		"two documents":   "#cloud-config\nhostname: a\n---\nhostname: b\n",
		"bad hostname":    "#cloud-config\nhostname: 'a;rm -rf /'\n",
		"relative path":   "#cloud-config\nwrite_files:\n  - path: etc/x\n    content: a\n",
		"dotdot path":     "#cloud-config\nwrite_files:\n  - path: /etc/../../x\n    content: a\n",
		"bad perm":        "#cloud-config\nwrite_files:\n  - path: /x\n    content: a\n    permissions: '4755'\n",
		"bad b64":         "#cloud-config\nwrite_files:\n  - path: /x\n    encoding: b64\n    content: '!!'\n",
		"bad encoding":    "#cloud-config\nwrite_files:\n  - path: /x\n    encoding: gzip\n    content: a\n",
		"key with option": "#cloud-config\nusers:\n  - name: a\n    ssh_authorized_keys: ['command=\"x\" " + goodKey + "']\n",
		"bad user":        "#cloud-config\nusers:\n  - name: 'a b'\n",
		"too big":         "#cloud-config\n" + strings.Repeat("#", MaxInput),
	}
	for name, in := range cases {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidKey(t *testing.T) {
	if err := ValidKey(goodKey); err != nil {
		t.Error(err)
	}
	for _, k := range []string{"", "ssh-ed25519", goodKey + "\nssh-rsa AAAA", "rsa-foo AAAA x", "ssh-ed25519 !!!"} {
		if ValidKey(k) == nil {
			t.Errorf("accepted %q", k)
		}
	}
}

func FuzzParseCloudConfig(f *testing.F) {
	f.Add([]byte("#cloud-config\nhostname: a\n"))
	f.Add([]byte("#cloud-config\nwrite_files:\n  - path: /x\n    content: y\nruncmd:\n  - [a, b]\n  - c\n"))
	f.Add([]byte("#cloud-config\nusers:\n  - name: u\n    ssh_authorized_keys: [" + goodKey + "]\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := Parse(b)
		if err != nil {
			return
		}
		for _, w := range c.WriteFiles {
			dotdot := false
			for _, el := range strings.Split(w.Path, "/") {
				if el == ".." {
					dotdot = true
				}
			}
			if !strings.HasPrefix(w.Path, "/") || dotdot || w.Perm > 0o777 {
				t.Fatalf("unsafe accepted: %+v", w)
			}
		}
	})
}
