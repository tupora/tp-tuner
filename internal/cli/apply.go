// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"cmp"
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
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/postgres"
	"github.com/tupora/tp-tuner/internal/report"
	"github.com/tupora/tp-tuner/internal/store"
)

func init() { Register(newApplyCmd) }

const maxWALNote = "Note: max_wal_size is raised: WAL on disk may grow to that size, so check the free space."

func newApplyCmd() *cobra.Command {
	var o recommendOptions
	var yes, allowReplica, allowLow bool
	var selector string
	cmd := &cobra.Command{
		Use:   "apply <target>",
		Short: "Apply recommendations; a dry run unless --yes",
		Long: "Apply recommendations to a PostgreSQL or MySQL server.\n\n" +
			"Without --yes nothing is changed and no file is written. With --yes the settings that can change\n" +
			"online are applied one by one after a rollback file is written, and those that need a restart\n" +
			"are written to a config fragment beside it.\n\n" +
			"Skipped are advice of low confidence (--allow-low-confidence), what rests on the RAM or CPUs of\n" +
			"the database host unless --ram and --cpus state them, and a raise that stored counters may already\n" +
			"have caused, or counters whose start is unknown. A replica is refused (--allow-replica), as are\n" +
			"stored samples that are old, and\n" +
			"Prometheus samples unless --confirm-selector repeats the configured selector. On MySQL, samples of\n" +
			"another server_id are refused, as are those naming none where others name one.",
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

			var confirmed *string
			if cmd.Flags().Changed(confirmSelectorFlag) {
				confirmed = &selector
			}
			history, stale := historyGate(an, t, o, confirmed)
			in := planInput(an, o)
			in.AllowLowConfidence = allowLow
			req := change.Request{
				Adapter: an.adapter, Input: in, Target: args[0], Engine: t.Engine, Version: an.info.Version,
				Server: an.info.Server, Dir: dir, Now: now(), AllowReplica: allowReplica,
			}
			if !allowReplica && an.info.Server.Role != engine.RolePrimary {
				stale = errors.Join(change.NotPrimary(an.info.Server.Role), stale)
			}

			out := &lines{w: cmd.OutOrStdout()}
			if !yes {
				out.printf("Dry run for %s (%s %s): nothing is changed and no file is written.",
					plain(an.report.Target), plain(an.report.Engine), plain(an.report.Version))
			}
			// Everything to weigh is said before the first change.
			if w := change.StandbyWarning(an.info.Topology.Replicas, knobNames(in.Recs)); w != "" {
				an.report.Warnings = append(an.report.Warnings, w)
			}
			printWarnings(out, an.report.Warnings)
			out.printf("Server role: %s", plain(cmp.Or(an.info.Server.Role, "unknown")))
			for _, line := range history {
				out.printf("%s", line)
			}
			if len(in.Recs) > 0 && out.err == nil {
				out.err = report.Details(out.w, in.Recs)
			}
			if !yes {
				dryRun(cmd.Context(), out, an, in, dir, stale, yesCommand(cmd, args[0]))
				return out.err
			}
			if stale != nil {
				printRefused(out, change.MakePlan(in))
				return errors.Join(fmt.Errorf("nothing was changed: %w", stale), out.err)
			}
			listed := false // the skipped settings are printed once
			req.Begin = func(res change.Result) {
				listed = true
				printBegun(out, res)
			}
			res, err := change.Apply(cmd.Context(), req)
			printResult(out, res, err == nil, listed)
			return errors.Join(err, out.err)
		},
	}
	o.addFlags(cmd)
	f := cmd.Flags()
	f.BoolVar(&yes, "yes", false, "change the server; without it nothing is changed")
	f.BoolVar(&allowReplica, "allow-replica", false, "change a server that is a replica or whose role is unknown")
	f.BoolVar(&allowLow, "allow-low-confidence", false,
		"apply advice of low confidence too, such as that from under 24 hours of data")
	f.StringVar(&selector, confirmSelectorFlag, "",
		"with --source prometheus, the configured selector, to confirm that it is this server")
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
// checks of change.Apply, so that it offers nothing --yes would not do. refused
// is why the run as a whole would be, and yes the command that would follow.
func dryRun(ctx context.Context, out *lines, an *analysis, in change.Input, dir string, refused error, yes string) {
	// Only settings that change online need the server to be ready.
	blocked := refused
	if p := change.MakePlan(in); blocked == nil && len(p.Apply) > 0 {
		blocked = an.adapter.Preflight(ctx)
		if blocked == nil && an.info.Server.ID == "" {
			blocked = errors.New("the server gives no identifier, so a later rollback could not confirm it")
		}
	}
	if blocked == nil && len(in.Recs) > 0 {
		checked, err := change.Check(ctx, an.adapter, in, true)
		if err == nil {
			err = checked.Drift()
		}
		blocked = err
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
	printWarnings(out, checked.Warnings)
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
	case len(p.Apply)+len(p.Static) > 0:
	case len(p.Refused) > 0:
		out.printf("Nothing to apply: every recommendation was refused; --yes would change nothing and " +
			"write no file.")
		return
	default:
		out.printf("Nothing to apply.")
		return
	}
	if len(p.Apply) == 0 {
		out.printf("Run again with --yes to write the fragment; the server is not changed:")
	} else {
		if raisesMaxWAL(p.Apply) {
			out.printf(maxWALNote)
		}
		out.printf("Run again with --yes to apply:")
	}
	out.printf("  %s", yes)
}

// printResult reports an apply. On failure the error says what changed, so
// only the rest is printed.
func printResult(out *lines, res change.Result, ok, listed bool) {
	if !listed {
		printRefused(out, res.Plan)
	}
	if res.ID == "" {
		switch {
		case !ok:
		case len(res.Plan.Refused) > 0:
			out.printf("Nothing to apply: every recommendation was refused; nothing was changed and no file " +
				"was written.")
		default:
			out.printf("Nothing to apply; nothing was changed.")
		}
		return
	}
	out.printf("Change %s", res.ID)
	if !ok {
		return
	}
	if len(res.Applied) > 0 {
		out.printf("Applied and verified:")
		for _, s := range res.Applied {
			out.printf("  %s: %s -> %s%s%s", s.Knob, plain(s.From), plain(s.Now()), unitSuffix(plain(s.Unit)),
				plain(s.Shortfall()))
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

// printBegun says what is skipped, what to weigh, and how to undo the change,
// before anything is changed.
func printBegun(out *lines, res change.Result) {
	printRefused(out, res.Plan)
	printWarnings(out, res.Warnings)
	if raisesMaxWAL(res.Plan.Apply) {
		out.printf(maxWALNote)
	}
	if len(res.Plan.Apply) > 0 {
		out.printf("Change %s begins. Roll back with: tp-tuner rollback %s", res.ID, res.ID)
	}
}
