// guest-init is a first-boot agent for cloud guests: it reads the instance data
// OpenStack provides (metadata service or config drive) and applies it once per
// instance. OpenBSD first.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/cloud-boot/guest-init/internal/agent"
	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/guest-init/internal/platform"
	"github.com/cloud-boot/guest-init/internal/volume"
	"github.com/spf13/cobra"
)

// version is set by the release build (-ldflags "-X main.version=...").
var version = "dev"

// limitChild is a variable so a test can run the evaluator subcommand without
// limiting the test process itself.
var limitChild = config.LimitChild

// osExit allows tests to override os.Exit.
var osExit = os.Exit

func main() {
	if err := RootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		osExit(1)
	}
}

type options struct {
	root, user, source, metadataURL, driveDir, stateDir, console string
	devices                                                      []string
	timeout, scriptTimeout                                       time.Duration
	retries                                                      int
}

// RootCmd returns the top-level command.
func RootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:          "guest-init",
		Short:        "First-boot agent for cloud guests (cloud-init in Go)",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE:         func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.AddCommand(runCmd(), &cobra.Command{
		// The evaluator child of a #guest-init document (see internal/config):
		// the envelope on stdin, the result on stdout, under kernel limits.
		Use:    config.ChildArg,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			limitChild()
			return config.RunChild(cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}, &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(cmd.OutOrStdout(), version)
			return nil
		},
	})
	return root
}

func runCmd() *cobra.Command {
	var o options
	p := platform.Current()
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Fetch instance data and apply it, once per instance",
		Long: `Fetches instance data from the config drive and/or the metadata service,
then applies it: hostname, SSH host keys (regenerated once per instance and
printed on the console), authorized_keys of the login user, a #! user-data
script or a #guest-init HCL2 document (hostname, user, file, volume, run; see the
README).

Every action is recorded under <state-dir>/<instance-id>/ and not repeated on
the next boot; a new instance id runs everything again. The data volumes of a
document are mounted at every boot (OpenBSD only). With --root other than /,
files are written under that directory and no program is executed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, &o, p)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.root, "root", "/", "operate on this directory tree (every write is confined under it)")
	f.StringVar(&o.user, "user", p.DefaultUser, "login user that receives the metadata public keys")
	f.StringVar(&o.source, "datasource", "auto", "auto (config drive, then metadata service), configdrive or metadata")
	f.StringVar(&o.metadataURL, "metadata-url", datasource.DefaultMetadataURL, "metadata service base URL")
	f.StringVar(&o.driveDir, "config-drive-dir", "", "read the config drive from this mounted directory")
	f.StringArrayVar(&o.devices, "config-drive-dev", nil, "block device to probe for the config drive (repeatable; default: platform list)")
	f.StringVar(&o.stateDir, "state-dir", "/var/lib/guest-init", "per-instance marker directory, inside --root")
	f.StringVar(&o.console, "console", "", "also write the host key announcement to this file (e.g. /dev/console)")
	f.DurationVar(&o.timeout, "request-timeout", 5*time.Second, "metadata service per-request timeout")
	f.IntVar(&o.retries, "retries", 5, "metadata service retries per request")
	f.DurationVar(&o.scriptTimeout, "exec-timeout", 10*time.Minute, "limit for each script or run command")
	return cmd
}

// absPath is filepath.Abs; a variable so a test can make it fail (it only
// fails when the working directory is gone).
var absPath = filepath.Abs

func run(cmd *cobra.Command, o *options, p platform.Platform) error {
	ctx, stop := context.WithCancel(cmd.Context())
	defer stop()
	out := cmd.OutOrStdout()

	absRoot, err := absPath(o.root)
	if err != nil {
		return err
	}
	r, err := confine.Open(absRoot)
	if err != nil {
		return err
	}
	defer r.Close()

	var srcs []datasource.Source
	devs := o.devices
	if len(devs) == 0 {
		devs = p.ConfigDriveDevices
	}
	drive := &datasource.ConfigDrive{Dir: o.driveDir, Devices: devs}
	meta := &datasource.MetadataService{BaseURL: o.metadataURL, Timeout: o.timeout, Retries: o.retries}
	switch o.source {
	case "auto":
		srcs = []datasource.Source{drive, meta}
	case "configdrive":
		srcs = []datasource.Source{drive}
	case "metadata":
		srcs = []datasource.Source{meta}
	default:
		return fmt.Errorf("unknown --datasource %q", o.source)
	}
	var data *datasource.Data
	var errs []error
	for _, s := range srcs {
		if data, err = s.Fetch(ctx); err == nil {
			break
		}
		errs = append(errs, err)
	}
	if data == nil {
		return fmt.Errorf("no datasource answered: %w", errors.Join(errs...))
	}
	fmt.Fprintf(out, "guest-init: instance %s from %s (API %s)\n", data.InstanceID(), data.Source, data.Version)

	live := filepath.Clean(absRoot) == "/"
	var console io.Writer = out
	var closers []io.Closer
	if o.console != "" {
		f, err := os.OpenFile(o.console, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return fmt.Errorf("--console: %w", err)
		}
		closers = append(closers, f)
		console = io.MultiWriter(out, f)
	}
	defer func() {
		for _, c := range closers {
			c.Close()
		}
	}()

	var runner agent.Runner = agent.ExecRunner{Out: out, LogDir: "/var/log/guest-init"}
	if !live {
		runner = dryRunner{out}
	}
	a := &agent.Agent{
		Root: r, Platform: p, StateDir: o.stateDir, User: o.user,
		Runner: runner, Out: out, Console: console, Live: live, Timeout: o.scriptTimeout,
	}
	a.Volumes = volumes(p, live, a, out)
	return a.Apply(ctx, data)
}

// volumes returns what mounts data volumes: nil where that is not supported,
// and something that only says what it would do when --root is not /.
func volumes(p platform.Platform, live bool, a *agent.Agent, out io.Writer) agent.VolumeApplier {
	switch {
	case p.Name != "openbsd":
		return nil
	case !live:
		return dryVolumes{out}
	}
	return &volume.Manager{
		Exec:  volume.SystemExec{},
		Owner: a.AccountIDs,
		Logf:  func(f string, v ...any) { fmt.Fprintf(out, "guest-init: "+f+"\n", v...) },
	}
}

// dryVolumes is the volume counterpart of dryRunner: no disk is looked at.
type dryVolumes struct{ out io.Writer }

func (d dryVolumes) Apply(_ context.Context, vols []config.Volume) ([]string, error) {
	for _, v := range vols {
		fmt.Fprintf(d.out, "guest-init: (not executed, --root is not /) volume %s on %s\n", v.Name, v.Mount)
	}
	return nil, nil
}

// dryRunner is used when --root is not /: it never executes anything, so a
// test run in a temp directory cannot touch the machine it runs on.
type dryRunner struct{ out io.Writer }

func (d dryRunner) Run(_ context.Context, name string, args ...string) error {
	fmt.Fprintf(d.out, "guest-init: (not executed, --root is not /) %s %v\n", name, args)
	return nil
}
