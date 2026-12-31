// Package datasource fetches the instance data OpenStack hands a guest.
//
// Both transports -- the metadata service and the config drive -- serve the
// same tree (openstack/<version>/meta_data.json, user_data, ...), so one
// loader reads either through the small transport interface. EC2 or NoCloud
// sources slot in by implementing Source.
//
// Reference: https://docs.openstack.org/nova/latest/user/metadata.html
package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/cloud-boot/guest-init/internal/netdata"
)

// Size caps. meta_data.json carries user supplied "meta" and key material, so
// it gets a generous but finite bound. The compute API limits user_data to
// 65535 bytes after base64 encoding, so the decoded data a guest receives can
// never legitimately exceed that.
const (
	MaxMetaData = 1 << 20
	MaxUserData = 65535
)

// The dated API versions this agent understands. The service documents
// 2012-08-10 as the oldest and 2018-08-27 as the newest; the highest advertised
// version inside this window is used, so a newer service still works and an
// older one is served an older version.
const (
	MinVersion = "2012-08-10"
	MaxVersion = "2018-08-27"
)

// ErrNotFound is returned by a transport for an absent file.
var ErrNotFound = errors.New("datasource: not found")

// Key is one entry of meta_data.json "keys".
type Key struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Data string `json:"data"`
}

// Meta is the subset of meta_data.json this agent reads. Unknown fields are
// ignored here on purpose: the service is the platform's, and grows fields.
type Meta struct {
	UUID         string            `json:"uuid"`
	Hostname     string            `json:"hostname"`
	Name         string            `json:"name"`
	PublicKeys   map[string]string `json:"public_keys"`
	Keys         []Key             `json:"keys"`
	AvailZone    string            `json:"availability_zone"`
	LaunchIndex  int               `json:"launch_index"`
	ProjectID    string            `json:"project_id"`
	UserMetadata map[string]string `json:"meta"`
}

// Data is everything fetched for one instance.
type Data struct {
	Source   string
	Version  string
	Meta     Meta
	UserData []byte // nil when the instance has none
	// NetworkData is network_data.json, nil when there is none. A failure to
	// read it is kept in NetworkErr: it costs the network step, not the rest.
	NetworkData []byte
	NetworkErr  error
}

// InstanceID returns the identifier the per-instance marker is keyed on.
//
// It is meta_data.json "uuid": Nova's metadata builder starts the document
// with {'uuid': self.uuid}, where self.uuid is the instance UUID
// (nova/api/metadata/base.py, InstanceMetadata._metadata_as_json). The
// documentation page's example omits the field, which is why the source was
// read instead.
func (d *Data) InstanceID() string { return d.Meta.UUID }

// Source is a place instance data can come from.
type Source interface {
	Name() string
	Fetch(ctx context.Context) (*Data, error)
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidInstanceID reports whether id is safe to use as a directory name.
func ValidInstanceID(id string) bool { return idRe.MatchString(id) }

// transport reads files of the tree.
type transport interface {
	// Versions lists the entries under "openstack/".
	Versions(ctx context.Context) ([]string, error)
	// Get reads openstack/<version>/<file>; ErrNotFound when absent.
	Get(ctx context.Context, version, file string, max int64) ([]byte, error)
}

var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// candidates returns the usable versions, newest first. "latest" is kept as
// a last resort for a tree that advertises no dated version in the window.
func candidates(listed []string) []string {
	var dated []string
	hasLatest := false
	seen := map[string]bool{}
	for _, v := range listed {
		v = strings.Trim(strings.TrimSpace(v), "/")
		if seen[v] {
			continue
		}
		seen[v] = true
		if v == "latest" {
			hasLatest = true
		}
		if dateRe.MatchString(v) && v >= MinVersion && v <= MaxVersion {
			dated = append(dated, v)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dated)))
	if hasLatest {
		dated = append(dated, "latest")
	}
	return dated
}

func load(ctx context.Context, name string, t transport) (*Data, error) {
	listed, err := t.Versions(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: listing versions: %w", name, err)
	}
	cands := candidates(listed)
	if len(cands) == 0 {
		return nil, fmt.Errorf("%s: no supported version in %q (want %s..%s)", name, listed, MinVersion, MaxVersion)
	}
	var errs []error
	for _, v := range cands {
		raw, err := t.Get(ctx, v, "meta_data.json", MaxMetaData)
		if err != nil {
			errs = append(errs, fmt.Errorf("version %s: meta_data.json: %w", v, err))
			if errors.Is(err, ErrNotFound) {
				continue // an older version may have it
			}
			return nil, fmt.Errorf("%s: %w", name, errors.Join(errs...))
		}
		meta, err := ParseMeta(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: version %s: %w", name, v, err)
		}
		ud, err := t.Get(ctx, v, "user_data", MaxUserData)
		switch {
		case errors.Is(err, ErrNotFound):
			ud = nil
		case err != nil:
			return nil, fmt.Errorf("%s: version %s: user_data: %w", name, v, err)
		}
		d := &Data{Source: name, Version: v, Meta: *meta, UserData: ud}
		nd, err := t.Get(ctx, v, "network_data.json", netdata.MaxBody)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			d.NetworkErr = fmt.Errorf("%s: version %s: network_data.json: %w", name, v, err)
		default:
			d.NetworkData = nd
		}
		return d, nil
	}
	return nil, fmt.Errorf("%s: %w", name, errors.Join(errs...))
}

// ParseMeta decodes meta_data.json and checks the instance id.
func ParseMeta(raw []byte) (*Meta, error) {
	var m Meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("meta_data.json: %w", err)
	}
	if !ValidInstanceID(m.UUID) {
		return nil, fmt.Errorf("meta_data.json: uuid %q is missing or not a safe identifier", m.UUID)
	}
	return &m, nil
}
