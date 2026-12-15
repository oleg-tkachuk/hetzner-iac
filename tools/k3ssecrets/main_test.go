package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/secretout"
)

func TestRun_GeneratesAParsableBundle(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	require.NoError(t, run([]string{"generate", "platform-k3s"}, nil, &out, false, time.Now()))

	_, err := clusterspec.ParseK3sSecrets(out.String())
	require.NoError(t, err)
}

func TestRun_RefusesATerminal(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"generate", "x"}, {"renew-admin"}} {
		err := run(args, strings.NewReader(""), &bytes.Buffer{}, true, time.Now())
		require.ErrorIs(t, err, secretout.ErrTerminal)
	}
}

func TestRun_RenewKeepsEveryCA(t *testing.T) {
	t.Parallel()

	var first bytes.Buffer
	require.NoError(t, run([]string{"generate", "platform-k3s"}, nil, &first, false, time.Now()))

	var renewed bytes.Buffer
	require.NoError(t, run([]string{"renew-admin"}, strings.NewReader(first.String()), &renewed, false,
		time.Now().Add(time.Hour)))

	before, err := clusterspec.ParseK3sSecrets(first.String())
	require.NoError(t, err)
	after, err := clusterspec.ParseK3sSecrets(renewed.String())
	require.NoError(t, err)

	assert.Equal(t, before.ServerCA, after.ServerCA)
	assert.Equal(t, before.ClientCA, after.ClientCA)
	assert.NotEqual(t, before.Admin.Cert, after.Admin.Cert)
}

func TestRun_RejectsAnUnknownCommand(t *testing.T) {
	t.Parallel()

	require.Error(t, run([]string{"rotate"}, nil, &bytes.Buffer{}, false, time.Now()))
}
