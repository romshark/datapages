package experiment_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/romshark/datapages/internal/experiment"
)

func TestParse(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want experiment.Set
	}{
		"empty":         {"", experiment.Set{}},
		"router":        {"router", experiment.Set{Router: true}},
		"repeated":      {"router,router", experiment.Set{Router: true}},
		"empty element": {",router,", experiment.Set{Router: true}},
		"spaces":        {" router ", experiment.Set{Router: true}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := experiment.Parse(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseUnknown(t *testing.T) {
	for name, in := range map[string]string{
		"unknown":       "routing",
		"after a known": "router,nosuch",
		"case":          "Router",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := experiment.Parse(in)
			require.ErrorContains(t, err, "unknown experiment")
			require.ErrorContains(t, err, experiment.EnvVar)
		})
	}
}

// TestStringParsesBack tests that String writes a list Parse reads back.
func TestStringParsesBack(t *testing.T) {
	for _, s := range []experiment.Set{{}, {Router: true}} {
		got, err := experiment.Parse(s.String())
		require.NoError(t, err)
		require.Equal(t, s, got)
	}
}
