// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/engine/postgres"
)

func init() { Register(newRollbackCmd) }

func newRollbackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback <change-id>",
		Short: "Restore the values recorded before an apply",
		Long: "Restore the values recorded before an apply, on the server they were changed on.\n\n" +
			"A setting changed by someone else since is left alone and reported, as is a MySQL I/O capacity\n" +
			"setting whose earlier value would now move the other one; the rest is restored. The rollback file\n" +
			"and its directory must be owned by the user tp-tuner runs as. When the lock file cannot be\n" +
			"opened, the rollback warns and goes on without the lock.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := change.DefaultDir()
			if err != nil {
				return err
			}
			r, err := change.Load(dir, args[0])
			if err != nil {
				return err
			}
			// Held until the end, and the file read again under it.
			out := &lines{w: cmd.OutOrStdout()}
			unlock, err := change.Lock(dir, r.ID)
			switch {
			// A way back must not depend on the file system taking writes.
			case errors.Is(err, change.ErrLockFile):
				out.printf("Warning: %s. Rolling back without the lock: make sure that no other tp-tuner is "+
					"applying or rolling back change %s.", plain(err.Error()), r.ID)
			case err != nil:
				return err
			default:
				defer unlock()
			}
			if r, err = change.Load(dir, r.ID); err != nil {
				return err
			}
			if !slices.ContainsFunc(r.Changes, func(c change.Entry) bool {
				return c.Status == change.StatusStarted || c.Status == change.StatusApplied
			}) {
				out.printf("Change %s has nothing to roll back: it was restored already, or nothing was applied.", r.ID)
				return out.err
			}
			t, err := loadTarget(r.Target)
			if err != nil {
				return err
			}
			if t.Engine != r.Engine {
				return fmt.Errorf("target %q is now a %s target, the change was made on %s", r.Target, t.Engine, r.Engine)
			}
			ctx := cmd.Context()
			a, done, err := connect(ctx, t)
			if err != nil {
				return err
			}
			defer done()
			info, err := a.Inspect(ctx)
			if err != nil {
				return err
			}
			if why := change.SameServer(r, info.Server); why != "" {
				return fmt.Errorf("target %q is not the server change %s was made on (%s); nothing was changed",
					r.Target, r.ID, why)
			}
			if info.ManagedService != "" {
				return fmt.Errorf("managed service detected (%s): tp-tuner does not change its settings", info.ManagedService)
			}
			// A restart and a standby promoted behind the same name look alike.
			r.KeepOpen = r.Engine == postgres.Name && r.Server.Instance != info.Server.Instance
			if r.KeepOpen {
				out.printf("Warning: the server process has started again since the change, or a standby " +
					"was promoted behind the same name.")
			}
			res, err := change.Rollback(ctx, a, r, dir)
			for _, w := range res.Warnings {
				out.printf("Warning: %s", plain(w))
			}
			if len(res.Restored) > 0 {
				out.printf("Restored and verified: %s", strings.Join(res.Restored, ", "))
			}
			if len(res.Already) > 0 {
				out.printf("Already as before: %s", strings.Join(res.Already, ", "))
			}
			if r.KeepOpen && len(res.Restored)+len(res.Already) > 0 {
				out.printf("The record of change %s stays open: this may not be the server that was changed. "+
					"Check the one that was, and run the rollback again there if it still has the change.", r.ID)
			}
			return errors.Join(err, out.err)
		},
	}
}
