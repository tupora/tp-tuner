// SPDX-License-Identifier: FSL-1.1-ALv2

package engine

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"time"
)

// CoupledError is returned by Set and Restore, before they change anything,
// when the server would change another setting, or cap this one, to go with it.
type CoupledError struct{ Reason string }

func (e CoupledError) Error() string { return e.Reason }

// NoRerunError is returned by Set and Restore when running the command again
// would end the same way; the reason says what to do instead.
type NoRerunError struct{ Reason string }

func (e NoRerunError) Error() string { return e.Reason }

// SettingState is one setting as the server holds it now.
type SettingState struct {
	// Live is the value in effect, raw and in the server's own unit, in the
	// format of Config.Settings[name].Value.
	Live string
	// Persisted is the value stored by SET PERSIST or ALTER SYSTEM, as stored;
	// nil when there is none.
	Persisted *string
	// Problem says why this setting cannot safely be changed right now; empty
	// when it can.
	Problem string
	// Changed says that a value that is not persisted may have been set since
	// the server started, which only some servers tell.
	Changed bool
	// StoredAge is how long ago Persisted, or the value of a Changed setting,
	// may last have been set, by the server's clock: it was set no later than
	// that. Zero is unknown.
	StoredAge time.Duration
	// SinceStart says that Persisted has been in place since the server
	// started, so that no counter the server has counted since then is older.
	// Only a server whose counters do not survive a restart may set it.
	SinceStart bool
	// ReloadedAge is set for a value from a configuration file or the command
	// line, whose entries bear no time: counting that began longer ago than this
	// began before the server last loaded them.
	ReloadedAge time.Duration
	// Chunk is set for a setting the server may leave short of the value asked
	// for by whole chunks of this size.
	Chunk int64
	// Busy says that the server is still putting a value into effect.
	Busy string
	// Unheld says why Live cannot be taken for what the server really holds, as
	// it holds something else or does not say; empty otherwise. The setting is
	// then not in any earlier state, whatever Live reads.
	Unheld string
}

// Is reports whether the running value is value, as far as the server can make
// it so.
func (s SettingState) Is(value string) bool { return Reached(s.Live, value, s.Chunk) }

// maxShortfall is the inverse of the largest share of a value the server may
// stay below it: 200 is 0.5%.
const maxShortfall = 200

// Reached reports whether live is value, or, with a chunk, short of it by
// whole chunks that are at most 0.5% of it.
func Reached(live, value string, chunk int64) bool {
	if SameValue(live, value) {
		return true
	}
	have, okHave := new(big.Int).SetString(live, 10)
	want, okWant := new(big.Int).SetString(value, 10)
	if chunk <= 0 || !okHave || !okWant {
		return false
	}
	short := new(big.Int).Sub(want, have)
	return short.Sign() > 0 &&
		new(big.Int).Rem(short, big.NewInt(chunk)).Sign() == 0 &&
		new(big.Int).Mul(short, big.NewInt(maxShortfall)).Cmp(want) <= 0
}

// Owned names the settings of a change that may have touched the server and,
// for each, the persisted values that are the change's own; nil stands for no
// persisted entry.
type Owned map[string][]*string

// Changer changes settings of a server. Nothing else an adapter does writes.
type Changer interface {
	// Preflight returns a server-wide reason not to change any setting.
	Preflight(ctx context.Context) error
	// RestorePreflight returns a server-wide reason not to restore any setting
	// of the change own now, or else a warning about what a restore would do
	// besides; both may be empty.
	RestorePreflight(ctx context.Context, own Owned) (warning string, err error)
	// State reads one setting.
	State(ctx context.Context, name string) (SettingState, error)
	// SetStatement is the statement Set runs, for a dry run.
	SetStatement(name, value string) (string, error)
	// Set stores value and puts it in effect. It returns once the server
	// reports the value, or with an error when it does not.
	Set(ctx context.Context, name, value string) error
	// Restore brings back the live and the persisted value of an earlier
	// State.
	Restore(ctx context.Context, name string, to SettingState) error
}

var (
	settingName = regexp.MustCompile(`^[a-z_]+$`)
	// Letters, digits, "_ . + -", and one optional space before a unit.
	postgresValue = regexp.MustCompile(`^[A-Za-z0-9_.+-]+( [A-Za-z]+)?$`)
	mysqlValue    = regexp.MustCompile(`^[0-9]+$`)
)

// CheckName rejects a setting name that may not appear in a statement.
func CheckName(name string) error {
	if !settingName.MatchString(name) {
		return fmt.Errorf("setting name %q is not allowed", name)
	}
	return nil
}

// CheckValue rejects a value that may not appear in a statement of the engine.
func CheckValue(engineName, value string) error {
	var allowed *regexp.Regexp
	switch engineName {
	case "postgres":
		allowed = postgresValue
	case "mysql":
		allowed = mysqlValue
	default:
		return fmt.Errorf("applying changes is not supported for engine %q", engineName)
	}
	if !allowed.MatchString(value) {
		return fmt.Errorf("value %q is not allowed in a %s statement", value, engineName)
	}
	return nil
}

// SameValue reports whether two values are equal, as numbers when both are
// numbers.
func SameValue(a, b string) bool {
	if a == b {
		return true
	}
	x, okX := new(big.Rat).SetString(a)
	y, okY := new(big.Rat).SetString(b)
	return okX && okY && x.Cmp(y) == 0
}
