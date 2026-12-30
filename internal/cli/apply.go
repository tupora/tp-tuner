// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/engine/postgres"
	"github.com/tupora/tp-tuner/internal/store"
)

func init() { Register(newApplyCmd) }

const maxWALNote = "Note: max_wal_size is raised: WAL on disk may grow to that size, so check the free space."

func newApplyCmd() *cobra.Command {
	var o recommendOptions
	var yes bool
	cmd := &cobra.Command{
		Use:   "apply <target>",
		Short: "Apply recommendations; a dry run unless --yes",
		Long: "Apply recommendations to a PostgreSQL or MySQL server.\n\n" +
			"Without --yes nothing is changed and no file is written. With --yes the settings that can change\n" +
			"online are applied one by one after a rollback file is written, and those that need a restart\n" +
			"are written to a config fragment beside it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.validate(cmd); err != nil {
				return err
			}
			t, err := loadTarget(args[0])
			if err != nil {
				return err
			}
			dir, err := change.DefaultDir()
			if err != nil {
				return err
			}
			// Opening the snapshot store would create it.
			if !yes && o.source == sourceSnapshots {
				path, err := store.DefaultPath()
				if err != nil {
					return err
				}
				if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("there is no snapshot store at %s; run `tp-tuner collect %s` first", path, args[0])
				}
			}
			an, err := analyzeOpen(cmd.Context(), args[0], t, o)
			if err != nil {
				return err
			}
			defer an.close()

			in := change.Input{Recs: an.report.Recommendations, Guard: an.guard, Settings: an.conf.Settings}
			out := &lines{w: cmd.OutOrStdout()}
			if !yes {
				dryRun(cmd.Context(), out, an, in, dir)
				return out.err
			}
			res, err := change.Apply(cmd.Context(), change.Request{
				Adapter: an.adapter, Input: in, Target: args[0], Engine: t.Engine,
				Version: an.info.Version, Server: an.info.Server, Dir: dir, Now: now(),
			})
			printWarnings(out, an.report.Warnings)
			printResult(out, res, err == nil)
			return errors.Join(err, out.err)
		},
	}
	o.addFlags(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "change the server; without it nothing is changed")
	return cmd
}

// lines writes lines and keeps the first error.
type lines struct {
	w   io.Writer
	err error
}

func (l *lines) printf(format string, args ...any) {
	if l.err == nil {
		_, l.err = fmt.Fprintf(l.w, format+"\n", args...)
	}
}

// plain keeps server-supplied text on one line and free of control characters.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}

func printWarnings(out *lines, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	out.printf("Warnings:")
	for _, w := range warnings {
		out.printf("  - %s", plain(w))
	}
}

func printRefused(out *lines, p change.Plan) {
	if len(p.Refused) == 0 {
		return
	}
	out.printf("Refused:")
	for _, r := range p.Refused {
		out.printf("  %s: %s", plain(r.Knob), plain(r.Reason))
	}
}

func raisesMaxWAL(steps []change.Step) bool {
	return slices.ContainsFunc(steps, func(s change.Step) bool { return s.Knob == "max_wal_size" && s.Increase })
}

func unitSuffix(unit string) string {
	if unit == "" {
		return ""
	}
	return " (unit " + unit + ")"
}

// dryRun runs the read-only checks and says what --yes would do. It makes the
// checks of change.Apply, so that it offers nothing --yes would not do.
func dryRun(ctx context.Context, out *lines, an *analysis, in change.Input, dir string) {
	out.printf("Dry run for %s (%s %s): nothing is changed and no file is written.",
		plain(an.report.Target), plain(an.report.Engine), plain(an.report.Version))
	printWarnings(out, an.report.Warnings)

	// Only settings that change online are checked: a plan of a fragment alone
	// is written whatever the server's state.
	var blocked error
	if p := change.MakePlan(in); len(p.Apply) > 0 {
		blocked = an.adapter.Preflight(ctx)
		if blocked == nil && an.info.Server.ID == "" {
			blocked = errors.New("the server gives no identifier, so a later rollback could not confirm it")
		}
		if blocked == nil {
			checked, err := change.Check(ctx, an.adapter, in, true)
			if err == nil {
				err = checked.Drift()
			}
			blocked = err
		}
	}
	// Without strict, a state that cannot be read is a refusal, not an error.
	checked, _ := change.Check(ctx, an.adapter, in, false)
	p := checked.Plan
	switch {
	case p.Managed != "":
		out.printf("apply --yes would fail: managed service detected (%s).", plain(p.Managed))
		printRefused(out, p)
		return
	case blocked != nil:
		out.printf("apply --yes would change nothing: %s", plain(blocked.Error()))
		printRefused(out, p)
		return
	}
	if len(p.Apply) > 0 {
		out.printf("Would apply now, in this order:")
		for _, s := range p.Apply {
			q, err := an.adapter.SetStatement(s.Knob, s.To)
			if err != nil {
				q = err.Error()
			}
			out.printf("  %s;  -- was %s%s", plain(q), plain(s.From), unitSuffix(plain(s.Unit)))
		}
		if an.report.Engine == postgres.Name {
			out.printf("  (each followed by SELECT pg_reload_conf())")
		}
	}
	if len(p.Static) > 0 {
		out.printf("Would write this fragment, for a restart, to %s:",
			dir+string(os.PathSeparator)+change.FragmentName(an.report.Engine, "<change-id>"))
		out.printf("%s", strings.TrimRight(change.Fragment(an.report.Engine, "<change-id>", p.Static), "\n"))
	}
	printRefused(out, p)
	switch {
	case len(p.Apply)+len(p.Static) == 0:
		out.printf("Nothing to apply.")
		return
	case len(p.Apply) == 0:
		out.printf("Run again with --yes to write the fragment; the server is not changed.")
		return
	}
	if raisesMaxWAL(p.Apply) {
		out.printf(maxWALNote)
	}
	out.printf("Run again with --yes to apply.")
}

// printResult reports an apply. On failure the error says what changed, so
// only the rest is printed.
func printResult(out *lines, res change.Result, ok bool) {
	printRefused(out, res.Plan)
	if res.ID == "" {
		if ok {
			out.printf("Nothing to apply; nothing was changed.")
		}
		return
	}
	out.printf("Change %s", res.ID)
	if raisesMaxWAL(res.Applied) {
		out.printf(maxWALNote)
	}
	if !ok {
		return
	}
	if len(res.Applied) > 0 {
		out.printf("Applied and verified:")
		for _, s := range res.Applied {
			out.printf("  %s: %s -> %s%s", s.Knob, plain(s.From), plain(s.To), unitSuffix(plain(s.Unit)))
		}
	}
	if res.Fragment != "" {
		out.printf("Config fragment, not installed, needs a restart: %s", res.Fragment)
	}
	if res.Record != "" {
		out.printf("Rollback file: %s", res.Record)
		out.printf("Roll back with: tp-tuner rollback %s", res.ID)
	} else {
		out.printf("The server was not changed.")
	}
}
