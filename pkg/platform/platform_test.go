package platform

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestCommonFlagsLongOnlyAndAliasNormalization(t *testing.T) {
	fs := pflag.NewFlagSet("qemu", pflag.ContinueOnError)
	fs.SetNormalizeFunc(NormalizeAliases(map[string]string{
		"port": "ssh-port",
		"cpu":  "smp",
	}))

	var opts CommonQEMUOpts
	BindCommonQEMUFlags(fs, &opts, CommonQEMUOpts{
		SSHPort: 2324,
		MemMB:   2048,
		SMP:     2,
	})

	// Verify zero shorthand flags are registered.
	fs.VisitAll(func(f *pflag.Flag) {
		require.Empty(t, f.Shorthand, "flag --%s should not define a shorthand", f.Name)
	})

	require.NoError(t, fs.Parse([]string{"--port", "3000", "--cpu", "4"}))
	require.Equal(t, 3000, opts.SSHPort)
	require.Equal(t, 4, opts.SMP)
	require.True(t, fs.Changed("ssh-port"))
	require.True(t, fs.Changed("smp"))
}
