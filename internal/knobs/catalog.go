// SPDX-License-Identifier: FSL-1.1-ALv2

// Package knobs holds the embedded catalog of tunable settings per engine.
package knobs

import (
	"bytes"
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/tupora/tp-tuner/internal/recommend"
)

//go:embed *.yaml
var files embed.FS

// Reload values say whether a change takes effect without a restart.
const (
	ReloadDynamic = "dynamic"
	ReloadRestart = "restart"
)

// Type values mark a knob whose values are not numbers, so it has no bounds.
// A knob without a type is numeric.
const (
	TypeBoolean = "boolean"
	TypeEnum    = "enum"
)

// Knob describes one tunable setting over a range of server versions.
type Knob struct {
	Name        string                `yaml:"name"`
	MinVersion  string                `yaml:"min_version"`
	MaxVersion  string                `yaml:"max_version"` // empty means no upper bound
	Unit        string                `yaml:"unit"`
	Reload      string                `yaml:"reload"`
	Min         *float64              `yaml:"min"`
	Max         *float64              `yaml:"max"`
	Risk        recommend.Risk        `yaml:"risk"`
	ApplyMethod recommend.ApplyMethod `yaml:"apply_method"`
	Memory      bool                  `yaml:"memory"`
	Durability  bool                  `yaml:"durability"`
	Type        string                `yaml:"type"`
}

// Supports reports whether the knob exists in the given server version.
func (k Knob) Supports(version string) bool {
	if CompareVersion(version, k.MinVersion) < 0 {
		return false
	}
	return k.MaxVersion == "" || Major(version) <= Major(k.MaxVersion)
}

// Clamp limits v to the knob's bounds.
func (k Knob) Clamp(v float64) float64 {
	if k.Min != nil {
		v = max(v, *k.Min)
	}
	if k.Max != nil {
		v = min(v, *k.Max)
	}
	return v
}

// Catalog is the knob list of one engine.
type Catalog struct {
	Engine string `yaml:"engine"`
	Knobs  []Knob `yaml:"knobs"`
}

// Get returns the entry for name that applies to version. An empty version
// returns the first entry with that name.
func (c *Catalog) Get(name, version string) (Knob, bool) {
	if c == nil {
		return Knob{}, false
	}
	for _, k := range c.Knobs {
		if k.Name == name && (version == "" || k.Supports(version)) {
			return k, true
		}
	}
	return Knob{}, false
}

// Load reads and validates the catalog of an engine.
func Load(engine string) (*Catalog, error) {
	b, err := files.ReadFile(engine + ".yaml")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("unknown engine %q (available: %s)", engine, strings.Join(Engines(), ", "))
	}
	if err != nil {
		return nil, fmt.Errorf("unknown engine %q: %w", engine, err)
	}
	var c Catalog
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s catalog: %w", engine, err)
	}
	if c.Engine != engine {
		return nil, fmt.Errorf("%s catalog declares engine %q", engine, c.Engine)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("invalid %s catalog: %w", engine, err)
	}
	return &c, nil
}

// Engines lists the engines that have a catalog.
func Engines() []string {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(e.Name(), ".yaml"))
	}
	return names
}

// Validate checks every entry of the catalog.
func (c *Catalog) Validate() error {
	var errs []error
	if len(c.Knobs) == 0 {
		errs = append(errs, errors.New("catalog has no knobs"))
	}
	for i, k := range c.Knobs {
		fail := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("knob %d %q: "+format, append([]any{i, k.Name}, args...)...))
		}
		if k.Name == "" {
			fail("name is required")
		}
		if Major(k.MinVersion) == 0 {
			fail("min_version is required")
		}
		if k.MaxVersion != "" && CompareVersion(k.MaxVersion, k.MinVersion) < 0 {
			fail("max_version is below min_version")
		}
		if k.Reload != ReloadDynamic && k.Reload != ReloadRestart {
			fail("reload must be %s or %s", ReloadDynamic, ReloadRestart)
		}
		switch k.Type {
		case "":
			if k.Min == nil || k.Max == nil {
				fail("min and max are required for a numeric knob; set type to %s or %s otherwise", TypeBoolean, TypeEnum)
			}
		case TypeBoolean, TypeEnum:
		default:
			fail("unknown type %q", k.Type)
		}
		if _, ok := recommend.UnitBytes(k.Unit); k.Unit != "" && !ok {
			fail("unknown unit %q", k.Unit)
		}
		if k.Min != nil && k.Max != nil && *k.Min > *k.Max {
			fail("min is above max")
		}
		if k.Risk == "" {
			fail("risk is required")
		}
		if k.ApplyMethod == "" {
			fail("apply_method is required")
		}
		for _, prev := range c.Knobs[:i] {
			if prev.Name == k.Name && overlaps(prev, k) {
				fail("version range overlaps another entry")
			}
		}
	}
	return errors.Join(errs...)
}

// Names returns the distinct knob names in catalog order.
func (c *Catalog) Names() []string {
	var names []string
	for _, k := range c.Knobs {
		if !slices.Contains(names, k.Name) {
			names = append(names, k.Name)
		}
	}
	return names
}

func overlaps(a, b Knob) bool {
	endsBefore := func(x, y Knob) bool {
		return x.MaxVersion != "" && Major(x.MaxVersion) < Major(y.MinVersion)
	}
	return !endsBefore(a, b) && !endsBefore(b, a)
}

// Major returns the leading number of a version such as "16.4", or 0.
func Major(version string) int {
	major, _ := splitVersion(version)
	return major
}

// CompareVersion compares the major and minor parts of two versions.
func CompareVersion(a, b string) int {
	aMajor, aMinor := splitVersion(a)
	bMajor, bMinor := splitVersion(b)
	return cmp.Or(cmp.Compare(aMajor, bMajor), cmp.Compare(aMinor, bMinor))
}

func splitVersion(v string) (major, minor int) {
	head, tail, _ := strings.Cut(v, ".")
	return leadingInt(head), leadingInt(tail)
}

func leadingInt(s string) int {
	end := len(s) - len(strings.TrimLeft(s, "0123456789"))
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0
	}
	return n
}
