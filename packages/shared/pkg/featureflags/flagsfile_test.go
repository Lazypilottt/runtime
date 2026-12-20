package featureflags

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// One flag of each type, declared only for these tests, so a value the file
// sets in the process-wide offline store reaches no other test.
var (
	fileTestBool   = NewBoolFlag("flags-file-test-bool", false)
	fileTestInt    = NewIntFlag("flags-file-test-int", 1)
	fileTestString = NewStringFlag("flags-file-test-string", "fallback")
	fileTestJSON   = NewJSONFlag("flags-file-test-json", ldvalue.Null())
)

func writeFlagsFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "flags.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// resetFileTestFlags puts the test flags' fallbacks back in the offline store.
func resetFileTestFlags() {
	store := launchDarklyOfflineStore
	store.Update(store.Flag(fileTestBool.Key()).VariationForAll(fileTestBool.Fallback()))
	store.Update(store.Flag(fileTestInt.Key()).ValueForAll(ldvalue.Int(fileTestInt.Fallback())))
	store.Update(store.Flag(fileTestString.Key()).ValueForAll(ldvalue.String(fileTestString.Fallback())))
	store.Update(store.Flag(fileTestJSON.Key()).ValueForAll(fileTestJSON.Fallback()))
}

func overrideKeys(overrides []flagOverride) []string {
	var keys []string
	for _, override := range overrides {
		keys = append(keys, override.key)
	}

	return keys
}

func TestReadFlagsFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		content     string
		wantKeys    []string
		wantUnknown []string
		wantErr     []string
	}{
		{
			name:     "a value of every type",
			content:  `{"flagValues": {"flags-file-test-bool": true, "flags-file-test-int": 400, "flags-file-test-string": "strict", "flags-file-test-json": {"106": ["173"]}}}`,
			wantKeys: []string{"flags-file-test-bool", "flags-file-test-int", "flags-file-test-json", "flags-file-test-string"},
		},
		{
			name:     "a JSON flag takes null",
			content:  `{"flagValues": {"flags-file-test-json": null}}`,
			wantKeys: []string{"flags-file-test-json"},
		},
		{
			name:     "a whole number written with a fraction is an integer",
			content:  `{"flagValues": {"flags-file-test-int": 400.0}}`,
			wantKeys: []string{"flags-file-test-int"},
		},
		{
			name:     "the network slot pool flags have no constructor but are declared",
			content:  `{"flagValues": {"network-new-slots-pool-size": 50, "network-reused-slots-pool-size": 0}}`,
			wantKeys: []string{"network-new-slots-pool-size", "network-reused-slots-pool-size"},
		},
		{
			name:        "a key no flag declares is skipped, not refused",
			content:     `{"flagValues": {"flags-file-test-bool": true, "flags-file-test-no-such-flag": 1}}`,
			wantKeys:    []string{"flags-file-test-bool"},
			wantUnknown: []string{"flags-file-test-no-such-flag"},
		},
		{
			name:    "an empty file object sets nothing",
			content: `{}`,
		},
		{
			name:    "a string for a boolean flag",
			content: `{"flagValues": {"flags-file-test-bool": "yes"}}`,
			wantErr: []string{`"flags-file-test-bool" is a flag of type boolean, got string "yes"`},
		},
		{
			name:    "a fraction for an integer flag",
			content: `{"flagValues": {"flags-file-test-int": 3.5}}`,
			wantErr: []string{`"flags-file-test-int" is a flag of type integer, got number 3.5`},
		},
		{
			name:    "a quoted number for an integer flag",
			content: `{"flagValues": {"flags-file-test-int": "400"}}`,
			wantErr: []string{`"flags-file-test-int" is a flag of type integer, got string "400"`},
		},
		{
			name:    "a number for a string flag",
			content: `{"flagValues": {"flags-file-test-string": 1}}`,
			wantErr: []string{`"flags-file-test-string" is a flag of type string, got number 1`},
		},
		{
			name:    "every mistyped value is reported at once",
			content: `{"flagValues": {"flags-file-test-bool": "yes", "flags-file-test-int": false, "flags-file-test-string": "fine"}}`,
			wantErr: []string{`"flags-file-test-bool"`, `"flags-file-test-int"`},
		},
		{
			name:    "full flag definitions",
			content: `{"flags": {"flags-file-test-bool": {"on": true}}}`,
			wantErr: []string{`only "flagValues" is supported`},
		},
		{
			name:    "a misspelled top-level field",
			content: `{"flagValue": {"flags-file-test-bool": true}}`,
			wantErr: []string{`unknown field "flagValue"`},
		},
		{
			name:    "malformed JSON",
			content: `{"flagValues": {"flags-file-test-bool": true}`,
			wantErr: []string{"parse"},
		},
		{
			name:    "a second object after the first",
			content: `{"flagValues": {}} {}`,
			wantErr: []string{"data after the JSON object"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			overrides, unknown, err := readFlagsFile(writeFlagsFile(t, tc.content))

			if len(tc.wantErr) > 0 {
				require.Error(t, err)
				for _, want := range tc.wantErr {
					require.ErrorContains(t, err, want)
				}
				assert.Contains(t, err.Error(), FlagsFileEnv, "the error names the variable to fix")
				assert.Nil(t, overrides, "a file with any error applies nothing")

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantKeys, overrideKeys(overrides))
			assert.Equal(t, tc.wantUnknown, unknown)
		})
	}
}

func TestReadFlagsFileMissing(t *testing.T) {
	t.Parallel()

	_, _, err := readFlagsFile(filepath.Join(t.TempDir(), "missing.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, FlagsFileEnv)
}

// The network slot pool flags stay out of the offline store so each node
// serves its own fallback, but a value from the file is served over it.
func TestFlagsFileSetsANetworkSlotPoolFlag(t *testing.T) {
	t.Parallel()

	overrides, _, err := readFlagsFile(writeFlagsFile(t, `{"flagValues": {"network-new-slots-pool-size": 50}}`))
	require.NoError(t, err)

	store := ldtestdata.DataSource()
	applyFlagOverrides(store, overrides)
	client, err := NewClientWithDatasource(store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.WithoutCancel(t.Context()))) })

	newFlag, reuseFlag := NetworkSlotPoolFlags(10, 7)

	value, served, err := client.IntFlagWithSource(t.Context(), newFlag)
	require.NoError(t, err)
	assert.True(t, served)
	assert.Equal(t, 50, value)

	value, served, err = client.IntFlagWithSource(t.Context(), reuseFlag)
	require.NoError(t, err)
	assert.False(t, served, "a flag the file leaves out keeps the node's fallback")
	assert.Equal(t, 7, value)
}

//nolint:paralleltest // t.Setenv
func TestNewClientAppliesTheFlagsFile(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(logger.ReplaceGlobals(t.Context(), logger.NewTracedLoggerFromCore(core)))
	t.Cleanup(resetFileTestFlags)

	t.Setenv(FlagsFileEnv, writeFlagsFile(t, `{"flagValues": {
		"flags-file-test-bool": true,
		"flags-file-test-int": 400,
		"flags-file-test-string": "strict",
		"flags-file-test-json": {"106": ["173"]},
		"flags-file-test-no-such-flag": true
	}}`))

	client, err := NewClient("", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.WithoutCancel(t.Context()))) })

	assert.True(t, client.BoolFlag(t.Context(), fileTestBool))
	assert.Equal(t, 400, client.IntFlag(t.Context(), fileTestInt))
	assert.Equal(t, "strict", client.StringFlag(t.Context(), fileTestString))
	wantJSON := ldvalue.Parse([]byte(`{"106": ["173"]}`))
	gotJSON := client.JSONFlag(t.Context(), fileTestJSON)
	assert.True(t, wantJSON.Equal(gotJSON), "want %s, got %s", wantJSON.JSONString(), gotJSON.JSONString())

	value, served := client.BoolFlagOverride(t.Context(), fileTestBool)
	assert.True(t, value)
	assert.True(t, served, "a value from the file is served, as one from LaunchDarkly is")
	assert.Equal(t, 1, fileTestInt.Fallback(), "the file replaces the served value, not the declared fallback")

	assert.Equal(t, 4, logs.FilterMessage("Feature flag set from the feature flags file").Len())
	skipped := logs.FilterMessage("Skipping a feature flags file key that no flag declares").All()
	require.Len(t, skipped, 1)
	assert.Equal(t, "flags-file-test-no-such-flag", skipped[0].ContextMap()["flag"])
}

//nolint:paralleltest // t.Setenv
func TestNewClientRefusesAMistypedFlagsFile(t *testing.T) {
	t.Cleanup(resetFileTestFlags)

	t.Setenv(FlagsFileEnv, writeFlagsFile(t, `{"flagValues": {"flags-file-test-int": 400, "flags-file-test-bool": "yes"}}`))

	client, err := NewClient("", "", "")
	require.ErrorContains(t, err, `"flags-file-test-bool" is a flag of type boolean`)
	assert.Nil(t, client)

	offline, err := NewClientWithDatasource(launchDarklyOfflineStore)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, offline.Close(context.WithoutCancel(t.Context()))) })
	assert.Equal(t, 1, offline.IntFlag(t.Context(), fileTestInt), "a refused file applies none of its values")
}

//nolint:paralleltest // t.Setenv
func TestFlagsFileReplacesAnEnvironmentFallback(t *testing.T) {
	t.Setenv("FLAGS_FILE_TEST_LIMIT", "5")
	flag := NewIntFlag("flags-file-test-env-limit", envIntOr("FLAGS_FILE_TEST_LIMIT", 1))
	require.Equal(t, 5, flag.Fallback())

	t.Setenv(FlagsFileEnv, writeFlagsFile(t, `{"flagValues": {"flags-file-test-env-limit": 9}}`))

	client, err := NewClient("", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.WithoutCancel(t.Context()))) })

	assert.Equal(t, 9, client.IntFlag(t.Context(), flag), "the file wins over the flag's own variable")
}

//nolint:paralleltest // t.Setenv
func TestNewClientWithoutTheFlagsFile(t *testing.T) {
	t.Setenv(FlagsFileEnv, "")

	client, err := NewClient("", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.WithoutCancel(t.Context()))) })

	assert.Equal(t, "fallback", client.StringFlag(t.Context(), fileTestString))
}
