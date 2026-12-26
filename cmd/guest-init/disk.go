package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/cloud-boot/guest-init/internal/grow"
	"github.com/spf13/cobra"
)

// goos is a variable so a test can take either branch on any host.
var goos = runtime.GOOS

// commander is a variable so that no test ever runs growfs(8) and friends on
// the machine that runs it.
var commander = func(out io.Writer) grow.Commander { return grow.Exec{Out: out} }

func diskCmd() *cobra.Command {
	disk := &cobra.Command{
		Use:   "disk",
		Short: "Work on the guest's disks",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	var name, root string
	growCmd := &cobra.Command{
		Use:   "grow",
		Short: "Grow the last partition of an OpenBSD disk to the end of the disk",
		Long: `Enlarges the OpenBSD MBR partition, the disklabel and the filesystem of the
partition that ends last, when the disk is larger than the installed image. The
filesystem is unmounted while growfs(8) runs: call it from
/etc/rc.securelevel (see the README). / is never grown.

When the disk cannot be grown, or has nothing to gain, one line says why, nothing
is changed and the exit status is 0. It is not 0 only when a step failed after
the filesystem had been unmounted.

With --root other than /, this is a dry run: the disk is read from
<root>/dev/r<disk>c, the plan is printed, nothing is written and no program is
executed. --disk is then required.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			dir, err := absPath(root)
			if err != nil {
				return err
			}
			// A root directory, which Windows spells with a volume.
			live := filepath.Clean(dir) == filepath.VolumeName(dir)+string(filepath.Separator)
			if live && goos != "openbsd" {
				fmt.Fprintf(out, "guest-init: disk grow: nothing changed: not supported on %s\n", goos)
				return nil
			}
			o := grow.Options{Disk: name, Out: out, Cmd: commander(out)}
			device := func(disk string) string { return filepath.Join(dir, "dev", "r"+disk+"c") }
			o.Open = func(disk string, write bool) (grow.Device, error) { return grow.OpenFile(device(disk), write) }
			if !live {
				if name == "" || name != filepath.Base(name) {
					fmt.Fprintln(out, "guest-init: disk grow: nothing changed: a dry run needs --disk, a disk name")
					return nil
				}
				info, err := os.Stat(device(name))
				if err != nil {
					return err
				}
				o.DryRunSectors = uint64(info.Size()) / 512
				if o.DryRunSectors == 0 {
					return fmt.Errorf("%s is not a disk image", device(name))
				}
			}
			return grow.Run(cmd.Context(), o)
		},
	}
	f := growCmd.Flags()
	f.StringVar(&name, "disk", "", "disk to grow, such as sd0 (default: the disk that holds /)")
	f.StringVar(&root, "root", "/", "other than /: dry run on the disk image under this directory")
	disk.AddCommand(growCmd)
	return disk
}
