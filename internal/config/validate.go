package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// ValidHostname checks RFC 1123 labels, at most 253 bytes overall.
func ValidHostname(h string) error {
	if h == "" || len(h) > 253 {
		return fmt.Errorf("bad length %d", len(h))
	}
	for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("bad label in %q", h)
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return fmt.Errorf("bad character %q in %q", r, h)
			}
		}
	}
	return nil
}

// ValidUserName accepts the portable user name set.
func ValidUserName(n string) bool {
	if n == "" || len(n) > 32 || n[0] == '-' {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

var keyTypes = map[string]bool{
	"ssh-ed25519": true, "ssh-rsa": true, "ssh-dss": true,
	"ecdsa-sha2-nistp256": true, "ecdsa-sha2-nistp384": true, "ecdsa-sha2-nistp521": true,
	"sk-ssh-ed25519@openssh.com": true, "sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// ValidKey accepts exactly one authorized_keys line made of a known key type, a
// base64 blob and an optional comment. Options (command=, from=) are refused:
// a key that arrives from metadata must grant a plain login, nothing more, and
// a newline must not smuggle in a second line.
func ValidKey(k string) error {
	if len(k) > 16384 {
		return errors.New("key too long")
	}
	for _, r := range k {
		if r < 0x20 || r == 0x7f {
			return errors.New("key holds a control character")
		}
	}
	f := strings.Fields(k)
	if len(f) < 2 {
		return errors.New("key needs a type and a blob")
	}
	if !keyTypes[f[0]] {
		return fmt.Errorf("unsupported key type %q", f[0])
	}
	if _, err := base64.StdEncoding.DecodeString(f[1]); err != nil {
		return fmt.Errorf("key blob is not base64: %w", err)
	}
	return nil
}
