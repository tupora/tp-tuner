// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

// No built-in rule proposes a durability knob, so the apply tests register
// their own. It proposes nothing unless a test turned it on; the tests that do
// are not parallel.
type applyRule struct{ engineName string }

var proposals atomic.Pointer[func(engine.Config) []recommend.Recommendation]

func init() {
	rules.Register(applyRule{"mysql"})
	rules.Register(applyRule{"postgres"})
}

func (r applyRule) ID() string          { return "integration.apply." + r.engineName }
func (r applyRule) Engine() string      { return r.engineName }
func (r applyRule) Applies(string) bool { return true }

func (r applyRule) Evaluate(in rules.Input) []recommend.Recommendation {
	if f := proposals.Load(); f != nil {
		return (*f)(in.Config)
	}
	return nil
}

func propose(t *testing.T, f func(engine.Config) []recommend.Recommendation) {
	t.Helper()
	proposals.Store(&f)
	t.Cleanup(func() { proposals.Store(nil) })
}

func proposal(knob, current, recommended, unit string) recommend.Recommendation {
	return recommend.Recommendation{
		Knob: knob, Current: current, Recommended: recommended, Unit: unit,
		Reason: "integration test", Confidence: recommend.ConfidenceHigh, Risk: recommend.RiskSafe,
		ApplyMethod: recommend.ApplyAlterSystem,
	}
}

// doubled proposes twice the current value of a setting without a unit.
func doubled(c engine.Config, knob string) recommend.Recommendation {
	current := c.Settings[knob].Value
	n, _ := strconv.Atoi(current)
	return proposal(knob, current, strconv.Itoa(2*n), "")
}

// applier runs the apply commands of one target, with its own changes
// directory.
type applier struct {
	ctx      context.Context
	target   config.Target
	password string
	dir      string
}

func newApplier(ctx context.Context, t *testing.T, target config.Target, password string) *applier {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "changes")
	t.Setenv(change.EnvDir, dir)
	return &applier{ctx: ctx, target: target, password: password, dir: dir}
}

func (a *applier) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return runOn(a.ctx, t, a.target, a.password, args...)
}

// stated are the host facts apply needs.
var stated = []string{"apply", "it", "--ram", "8GB", "--cpus", "4", "--storage", "ssd"}

// apply runs apply with --allow-low-confidence: a fresh container has run for
// less than 24 hours, so all advice about it is of low confidence.
func (a *applier) apply(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	return a.run(t, slices.Concat(stated, []string{"--allow-low-confidence"}, extra)...)
}

// skipsLowConfidence checks that apply --yes without the flag changes nothing.
func (a *applier) skipsLowConfidence(t *testing.T) {
	t.Helper()
	before := a.files(t)
	out, err := a.run(t, append(slices.Clone(stated), "--yes")...)
	if err != nil || !strings.Contains(out, "pass --allow-low-confidence") ||
		!strings.Contains(out, "Nothing to apply") {
		t.Errorf("apply without --allow-low-confidence: %v\n%s", err, out)
	}
	same(t, "files", a.files(t), before)
}

// dryRun runs apply without --yes and checks that it wrote no local file.
func (a *applier) dryRun(t *testing.T, extra ...string) string {
	t.Helper()
	before := a.files(t)
	out, err := a.apply(t, extra...)
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	t.Logf("dry run:\n%s", out)
	if after := a.files(t); after != before {
		t.Errorf("the dry run wrote %s", after)
	}
	return out
}

func (a *applier) files(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(a.dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// yes runs apply --yes, which must succeed, and returns the change.
func (a *applier) yes(t *testing.T, extra ...string) (*change.Record, string) {
	t.Helper()
	out, err := a.apply(t, append([]string{"--yes"}, extra...)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	t.Logf("apply:\n%s", out)
	_, rest, found := strings.Cut(out, "Roll back with: tp-tuner rollback ")
	if !found {
		t.Fatalf("no change was made:\n%s", out)
	}
	id, _, _ := strings.Cut(rest, "\n")
	record, err := change.Load(a.dir, strings.TrimSpace(id))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range record.Changes {
		if c.Status != change.StatusApplied {
			t.Errorf("%s is %s", c.Knob, c.Status)
		}
	}
	return record, out
}

func (a *applier) rollback(t *testing.T, id string) {
	t.Helper()
	out, err := a.run(t, "rollback", id)
	if err != nil {
		t.Fatalf("rollback: %v\n%s", err, out)
	}
	t.Logf("rollback:\n%s", out)
}

func entry(t *testing.T, r *change.Record, knob string) change.Entry {
	t.Helper()
	for _, c := range r.Changes {
		if c.Knob == knob {
			return c
		}
	}
	t.Fatalf("%s is not in the change: %+v", knob, r.Changes)
	return change.Entry{}
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

func testPassword() string { return rand.Text() }

// relay is a port that stays the same while a restarted container gets a new
// one, as a server's endpoint does.
type relay struct{ to atomic.Int64 }

func newRelay(t *testing.T, to int) (*relay, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	r := &relay{}
	r.to.Store(int64(to))
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go r.serve(client)
		}
	}()
	return r, listener.Addr().(*net.TCPAddr).Port
}

func (r *relay) serve(client net.Conn) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.FormatInt(r.to.Load(), 10)))
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	done := make(chan struct{}, 2)
	for _, pipe := range [][2]net.Conn{{server, client}, {client, server}} {
		go func() {
			_, _ = io.Copy(pipe[0], pipe[1])
			done <- struct{}{}
		}()
	}
	<-done
}
