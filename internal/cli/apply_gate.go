// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/recommend"
)

const (
	// Stored samples older than the limit no longer say what the server does.
	freshAtLeast = time.Hour
	freshAtMost  = 24 * time.Hour

	confirmSelectorFlag = "confirm-selector"
	serverIDSetting     = "server_id"
)

// planInput is what apply plans from.
func planInput(an *analysis, o recommendOptions) change.Input {
	in := change.Input{
		Recs: an.report.Recommendations, Guard: an.guard, Settings: an.conf.Settings, Analyzed: an.analyzed,
		// Without the flags the values are those detected on this machine.
		NoRAM: o.host.RAM == "", NoCPUs: o.host.CPUs == 0,
	}
	if an.history != nil {
		in.History = &change.History{}
		if !an.snapshot.From.IsZero() {
			in.History.Age = now().Sub(an.snapshot.From)
		}
	}
	return in
}

// historyGate says what apply must tell about stored samples, and why it must
// not act on them. selector is what --confirm-selector was given, or nil.
func historyGate(an *analysis, t config.Target, o recommendOptions, selector *string) (lines []string, blocked error) {
	if o.source != sourcePrometheus && selector != nil {
		return nil, fmt.Errorf("--%s applies to --source %s only", confirmSelectorFlag, sourcePrometheus)
	}
	if an.history == nil {
		return nil, nil
	}
	var reasons []error
	limit := min(max(freshAtLeast, 2*an.snapshot.Sampling), freshAtMost)
	age := now().Sub(an.snapshot.CollectedAt)
	lines = append(lines, fmt.Sprintf("Newest sample: %s old (apply takes up to %s).",
		age.Round(time.Second), limit.Round(time.Second)))
	if an.snapshot.CollectedAt.IsZero() || age > limit {
		reasons = append(reasons, fmt.Errorf("the newest sample is %s old, more than %s",
			age.Round(time.Second), limit.Round(time.Second)))
	}
	if o.source != sourcePrometheus {
		return lines, errors.Join(reasons...)
	}

	configured := ""
	if t.Prometheus != nil {
		configured = t.Prometheus.Selector
	}
	lines = append(lines, "Prometheus selector: "+plain(configured))
	if selector == nil || *selector != configured {
		reasons = append(reasons, fmt.Errorf("confirm that the selector {%s} is this server with --%s %s",
			plain(configured), confirmSelectorFlag, quoted(plain(configured))))
	}

	// MySQL exporters name the server; no confirmation outweighs another name.
	found, live := an.history.serverID, an.conf.Settings[serverIDSetting].Value
	switch {
	case found != "" && !sameInteger(found, live):
		reasons = append(reasons, fmt.Errorf("the samples behind the selector are of server_id %s, "+
			"the connected server has %q", plain(found), plain(live)))
	case found != "" && !an.history.unnamedSince:
		lines = append(lines, "The server behind the selector has the connected server's server_id, "+plain(found)+".")
	default:
		lines = append(lines, "The server behind the selector could not be verified: the newest samples "+
			"do not name it.")
	}
	return lines, errors.Join(reasons...)
}

func sameInteger(a, b string) bool {
	x, okX := new(big.Int).SetString(a, 10)
	y, okY := new(big.Int).SetString(b, 10)
	return okX && okY && x.Cmp(y) == 0
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:=,@%+-]+$`)

// quoted writes a value as one word of a shell command.
func quoted(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// yesCommand is the command that does what the dry run showed: the same flags,
// with --yes.
func yesCommand(cmd *cobra.Command, target string) string {
	words := []string{"tp-tuner", "apply", quoted(target), "--yes"}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		switch {
		case f.Name == "yes":
		case f.Value.Type() == "bool" && f.Value.String() == "true":
			words = append(words, "--"+f.Name)
		case f.Value.Type() == "bool":
			words = append(words, "--"+f.Name+"="+f.Value.String())
		default:
			words = append(words, "--"+f.Name, quoted(f.Value.String()))
		}
	})
	return strings.Join(words, " ")
}

func knobNames(recs []recommend.Recommendation) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.Knob
	}
	return out
}
