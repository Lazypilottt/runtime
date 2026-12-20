package featureflags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// FlagsFileEnv names a JSON file of flag values that a client without
// LaunchDarkly applies when it starts, so a deployment such as E2B Embed can
// set any flag, not only the ones whose fallback reads an environment
// variable. The file uses the "flagValues" format of LaunchDarkly's file data
// source, one value per flag key, served for every context:
//
//	{"flagValues": {"filesystem-only-checkpoint": true, "max-sandboxes-per-node": 400}}
//
// Every value is checked against the type its flag is declared with, and a
// value of the wrong type fails NewClient, so a service never starts on a
// value its operator did not mean. A key no flag declares, a typo or a flag a
// later release removed, is logged and skipped. A value from the file replaces
// the flag's fallback, including one its own environment variable set. With
// LaunchDarkly configured the file is ignored. The file is read once, at start.
const FlagsFileEnv = "FEATURE_FLAGS_FILE"

type flagKind string

const (
	boolKind   flagKind = "boolean"
	intKind    flagKind = "integer"
	stringKind flagKind = "string"
	jsonKind   flagKind = "JSON"
)

// declaredFlags holds the type of every flag key the constructors declared, so
// the flags file can check a value before it is applied. NewJSONFlag also runs
// after start in some tools, hence the lock.
var (
	declaredFlagsMu sync.Mutex
	declaredFlags   = map[string]flagKind{}
)

func declareFlag(name string, kind flagKind) {
	declaredFlagsMu.Lock()
	defer declaredFlagsMu.Unlock()

	declaredFlags[name] = kind
}

func declaredFlagKind(name string) (flagKind, bool) {
	declaredFlagsMu.Lock()
	defer declaredFlagsMu.Unlock()

	kind, ok := declaredFlags[name]

	return kind, ok
}

// accepts reports whether value is one a flag of this kind evaluates to.
func (k flagKind) accepts(value ldvalue.Value) bool {
	switch k {
	case boolKind:
		return value.Type() == ldvalue.BoolType
	case intKind:
		return value.IsInt()
	case stringKind:
		return value.Type() == ldvalue.StringType
	case jsonKind:
		return true
	}

	return false
}

type flagOverride struct {
	key   string
	kind  flagKind
	value ldvalue.Value
}

// flagsFile is the part of LaunchDarkly's file data source format the flags
// file supports. Flags and Segments are decoded only to refuse them: their
// targeting rules are LaunchDarkly's own format, which this file does not take.
type flagsFile struct {
	FlagValues map[string]ldvalue.Value `json:"flagValues"`
	Flags      json.RawMessage          `json:"flags"`
	Segments   json.RawMessage          `json:"segments"`
}

// readFlagsFile parses the file at path and checks each value against its
// flag's declared type. It returns the overrides, sorted by key, and the keys
// that no declared flag has. On an error nothing in the file may be applied.
func readFlagsFile(path string) ([]flagOverride, []string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", FlagsFileEnv, err)
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	var file flagsFile
	if err := decoder.Decode(&file); err != nil {
		return nil, nil, fmt.Errorf("%s: parse %s: %w", FlagsFileEnv, path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("%s: parse %s: data after the JSON object", FlagsFileEnv, path)
	}
	if len(file.Flags) > 0 || len(file.Segments) > 0 {
		return nil, nil, fmt.Errorf(`%s: %s: only "flagValues" is supported, not "flags" or "segments"`, FlagsFileEnv, path)
	}

	var overrides []flagOverride
	var unknown []string
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(file.FlagValues)) {
		value := file.FlagValues[key]

		kind, ok := declaredFlagKind(key)
		if !ok {
			unknown = append(unknown, key)

			continue
		}
		if !kind.accepts(value) {
			errs = append(errs, fmt.Errorf("%q is a flag of type %s, got %s %s", key, kind, value.Type(), value.JSONString()))

			continue
		}

		overrides = append(overrides, flagOverride{key: key, kind: kind, value: value})
	}
	if err := errors.Join(errs...); err != nil {
		return nil, nil, fmt.Errorf("%s: %s: %w", FlagsFileEnv, path, err)
	}

	return overrides, unknown, nil
}

// applyFlagOverrides writes each override into store, where it takes the place
// of the fallback the flag's constructor put there. A boolean flag keeps the
// two-variation shape NewBoolFlag gives it.
func applyFlagOverrides(store *ldtestdata.TestDataSource, overrides []flagOverride) {
	for _, override := range overrides {
		builder := store.Flag(override.key)
		if override.kind == boolKind {
			builder = builder.VariationForAll(override.value.BoolValue())
		} else {
			builder = builder.ValueForAll(override.value)
		}
		store.Update(builder)
	}
}

// loadFlagsFile applies the file FlagsFileEnv names, if any, to the offline
// store, and logs each value it set and each key it skipped.
func loadFlagsFile(ctx context.Context) error {
	path := os.Getenv(FlagsFileEnv)
	if path == "" {
		return nil
	}

	overrides, unknown, err := readFlagsFile(path)
	if err != nil {
		return err
	}

	applyFlagOverrides(launchDarklyOfflineStore, overrides)

	for _, key := range unknown {
		logger.L().Warn(ctx, "Skipping a feature flags file key that no flag declares",
			zap.String("flag", key), zap.String("path", path))
	}
	for _, override := range overrides {
		logger.L().Info(ctx, "Feature flag set from the feature flags file",
			zap.String("flag", override.key), zap.String("value", override.value.JSONString()), zap.String("path", path))
	}

	return nil
}
