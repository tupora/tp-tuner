// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/change"
)

func init() { Register(newRollbackCmd) }

func newRollbackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback <change-id>",
		Short: "Restore the values recorded before an apply",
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
			out := &lines{w: cmd.OutOrStdout()}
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
			if r.Server.Instance != "" && r.Server.Instance != info.Server.Instance {
				out.printf("Warning: the server process has started again since the change.")
			}
			// Only a warning: an apply whose reload failed leaves the files
			// newer than the last load, which must not block undoing it.
			if err := a.Preflight(ctx); err != nil {
				out.printf("Warning: %s", plain(err.Error()))
			}
			res, err := change.Rollback(ctx, a, r, dir)
			if len(res.Restored) > 0 {
				out.printf("Restored and verified: %s", strings.Join(res.Restored, ", "))
			}
			if len(res.Already) > 0 {
				out.printf("Already as before: %s", strings.Join(res.Already, ", "))
			}
			return errors.Join(err, out.err)
		},
	}
}
