package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// VolumeApplier brings the data volumes of a document to their mounted state
// and returns the mount points it could not mount (see internal/volume).
type VolumeApplier interface {
	Apply(ctx context.Context, vols []config.Volume) (failed []string, err error)
}

// volumesMax caps the record of the volumes of an instance.
const volumesMax = 64 << 10

// Volumes are mounted at every boot, and their document is evaluated once, so
// the evaluated list is kept beside the step markers.
func (a *Agent) volumesPath(id string) string {
	return path.Join(a.state(), id, "volumes.json")
}

func (a *Agent) recordVolumes(id string, vols []config.Volume) error {
	if vols == nil {
		vols = []config.Volume{}
	}
	b, _ := json.Marshal(vols) // strings, numbers and booleans: cannot fail
	return a.Root.WriteFile(a.volumesPath(id), append(b, '\n'), 0o600)
}

// recordedVolumes reads the record, and checks it as a document is checked. No
// record is no volume.
func (a *Agent) recordedVolumes(id string) ([]config.Volume, error) {
	b, err := a.Root.ReadFile(a.volumesPath(id), volumesMax)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var vols []config.Volume
	if err := json.Unmarshal(b, &vols); err != nil {
		return nil, err
	}
	c, err := schema.Build((&schema.Config{Volumes: vols}).Document())
	if err != nil {
		return nil, err
	}
	return c.Volumes, nil
}

// applyVolumes mounts the volumes and returns the mount points that hold none.
func (a *Agent) applyVolumes(ctx context.Context, vols []config.Volume) ([]string, error) {
	if len(vols) == 0 {
		return nil, nil
	}
	if a.Volumes == nil {
		var all []string
		for _, v := range vols {
			all = append(all, v.Mount)
		}
		return all, errors.New("data volumes are only supported on OpenBSD")
	}
	return a.Volumes.Apply(ctx, vols)
}

// under reports whether p is inside one of the directories.
func under(p string, dirs []string) (string, bool) {
	p = path.Clean("/" + p)
	for _, d := range dirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return d, true
		}
	}
	return "", false
}

// AccountIDs returns the user and group ids of an account of /etc/passwd.
func (a *Agent) AccountIDs(name string) (uid, gid int, err error) {
	_, uid, gid, err = a.passwd(name)
	if err != nil {
		err = fmt.Errorf("account %q: %w", name, err)
	}
	return uid, gid, err
}
