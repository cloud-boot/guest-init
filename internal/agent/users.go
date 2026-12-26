package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/platform"
	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// errNoUser says that /etc/passwd has no entry for a name.
var errNoUser = errors.New("does not exist (a user block creates it with create = true)")

// users creates the accounts of the user blocks that ask for it and writes the
// doas rules of those that were created. It runs before the keys are installed
// and before the document's files and commands, and is retried at the next
// boot until it succeeds.
func (a *Agent) users(ctx context.Context, cc *config.Config) error {
	var create []config.User
	for _, u := range cc.Users {
		if u.Create {
			create = append(create, u)
		}
	}
	if len(create) == 0 {
		return nil
	}
	ops := a.Platform.Users
	if ops == nil {
		return fmt.Errorf("creating users: %w", platform.ErrUnsupported)
	}
	h := platform.Host{Root: a.Root, Run: a.run, Live: a.Live, Logf: a.logf}
	var errs []error
	var doas []string
	for _, u := range create {
		if err := ops.Ensure(ctx, h, platform.Account{Name: u.Name, Groups: slices.Clone(u.Groups), Shell: u.Shell}); err != nil {
			errs = append(errs, fmt.Errorf("user %s: %w", u.Name, err))
			continue
		}
		if u.Doas == schema.DoasNopass {
			doas = append(doas, u.Name)
		}
	}
	// Called with no names too: that removes a rule the document no longer asks for.
	if err := ops.Doas(ctx, h, doas); err != nil {
		errs = append(errs, fmt.Errorf("doas: %w", err))
	}
	return errors.Join(errs...)
}

// toBeCreated says whether a user block of cc asks for name to be created.
func toBeCreated(cc *config.Config, name string) bool {
	return cc != nil && slices.ContainsFunc(cc.Users, func(u config.User) bool { return u.Name == name && u.Create })
}
