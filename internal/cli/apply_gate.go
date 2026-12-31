// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine/mysql"
	"github.com/tupora/tp-tuner/internal/history"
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
	line, err := checkServerID(an.history.used, an.conf.Settings[serverIDSetting].Value, an.snapshot.Sampling,
		t.Engine == mysql.Name)
	if line != "" {
		lines = append(lines, line)
	}
	return lines, errors.Join(append(reasons, err)...)
}

// checkServerID compares the server_id of every sample the analysis rests on
// with that of the connected server. It returns what to say about it, or why
// the samples must not be acted on. Where complete is set, the server names
// itself in its samples, and then a sample without the name is not acted on
// once another has it.
func checkServerID(samples []history.Sample, live string, sampling time.Duration, complete bool) (string, error) {
	var others []string
	named, unnamed := 0, 0
	last, lastUnnamed := -1, -1 // the newest of another server, and without a name
	for i, s := range samples {
		switch id := s.Server.ID; {
		// The source gives a sample without an ID that lies in a switch one of its
		// own, which is no number.
		case !sameInteger(id, id):
			unnamed++
			lastUnnamed = i
		case sameInteger(id, live):
			named++
		default:
			last = i
			if !slices.Contains(others, plain(id)) {
				others = append(others, plain(id))
			}
		}
	}
	switch {
	case last >= 0:
		// A window after the switch must not hold a sample without a name either.
		if complete {
			last = max(last, lastUnnamed)
		}
		return "", fmt.Errorf("the samples behind the selector include server_id %s, the connected server has %q; %s",
			strings.Join(others, ", "), plain(live), afterSwitch(samples[last+1:], live, sampling))
	case named == 0:
		return unverified, nil
	case unnamed > 0 && complete:
		advice := "wait for more samples that name it, or fix the exporter so that every sample does"
		if window := windowFrom(samples[lastUnnamed+1:], sampling); window != "" {
			advice = "use a --window that holds only samples that name it, such as --window " + window
		}
		return "", fmt.Errorf("%d of %d samples behind the selector name no server_id, so they cannot be told from "+
			"those of another server; %s", unnamed, len(samples), advice)
	case unnamed > 0:
		return unverified, nil
	}
	return "The server behind the selector has the connected server's server_id, " + plain(live) + ".", nil
}

const unverified = "The server behind the selector could not be verified: the samples do not name it."

// windowFrom is a --window that holds no sample before rest, empty when there
// is none.
func windowFrom(rest []history.Sample, sampling time.Duration) string {
	if len(rest) == 0 {
		return ""
	}
	// Two intervals later, so that the sample before the window is one of rest.
	window := (now().Sub(rest[0].At) - 2*sampling).Truncate(time.Minute)
	if window <= 0 {
		return ""
	}
	return strings.TrimSuffix(window.String(), "0s")
}

// afterSwitch suggests a window that holds none of another server. rest are
// the samples after the last one of another.
func afterSwitch(rest []history.Sample, live string, sampling time.Duration) string {
	if i := slices.IndexFunc(rest, func(s history.Sample) bool { return sameInteger(s.Server.ID, live) }); i >= 0 {
		if window := windowFrom(rest[i:], sampling); window != "" {
			return "use a --window that starts after the switch, such as --window " + window
		}
	}
	return "wait for more samples of the connected server, then use a --window that starts after the switch"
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
