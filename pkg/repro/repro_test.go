package repro

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetectMode(t *testing.T) {
	tmp := t.TempDir()

	elf := filepath.Join(tmp, "artifact")
	require.NoError(t, os.WriteFile(elf, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}, 0o755))
	m, err := DetectMode(elf, ModeAuto)
	require.NoError(t, err)
	require.Equal(t, ModeBinary, m)

	cFile := filepath.Join(tmp, "test.c")
	require.NoError(t, os.WriteFile(cFile, []byte("int main(void) { return 0; }\n"), 0o644))
	m, err = DetectMode(cFile, ModeAuto)
	require.NoError(t, err)
	require.Equal(t, ModeC, m)

	syzFile := filepath.Join(tmp, "test.prog")
	require.NoError(t, os.WriteFile(syzFile, []byte("openat(0xffffffffffffff9c, &(0x7f0000000000)='/dev/null', 0x0, 0x0)\n"), 0o644))
	m, err = DetectMode(syzFile, ModeAuto)
	require.NoError(t, err)
	require.Equal(t, ModeSyz, m)

	// Extensionless syz content heuristic.
	noExtSyz := filepath.Join(tmp, "case1")
	require.NoError(t, os.WriteFile(noExtSyz, []byte("# comment\nr0 = socket$inet(0x2, 0x1, 0x0)\n"), 0o644))
	m, err = DetectMode(noExtSyz, ModeAuto)
	require.NoError(t, err)
	require.Equal(t, ModeSyz, m)

	// Explicit override wins.
	m, err = DetectMode(cFile, ModeSyz)
	require.NoError(t, err)
	require.Equal(t, ModeSyz, m)
}

func TestParseHeaderJSON(t *testing.T) {
	src := `# {"threaded":true,"repeat":true,"procs":6,"sandbox":"namespace","tun":true,"close_fds":false}
r0 = socket(0x2, 0x1, 0x0)
`
	h := ParseHeader(src)
	require.NotNil(t, h.Threaded)
	require.True(t, *h.Threaded)
	require.NotNil(t, h.Repeat)
	require.Equal(t, 0, *h.Repeat)
	require.NotNil(t, h.Procs)
	require.Equal(t, 6, *h.Procs)
	require.NotNil(t, h.Sandbox)
	require.Equal(t, "namespace", *h.Sandbox)
	require.NotNil(t, h.Tun)
	require.True(t, *h.Tun)
	require.NotNil(t, h.CloseFDs)
	require.False(t, *h.CloseFDs)
}

func TestParseHeaderGoStructWithNested(t *testing.T) {
	src := `# {Threaded:false Repeat:true RepeatTimes:3 Procs:4 Sandbox:setuid NetInjection:true VhciInjection:true CloseFDs:true UseTmpDir:true HandleSegv:false LegacyOptions:{Collide:true Fault:false FaultCall:0 FaultNth:0}}
openat(0x0, 0x0, 0x0, 0x0)
`
	h := ParseHeader(src)
	require.NotNil(t, h.Threaded)
	require.False(t, *h.Threaded)
	require.NotNil(t, h.Repeat)
	require.Equal(t, 3, *h.Repeat)
	require.NotNil(t, h.Procs)
	require.Equal(t, 4, *h.Procs)
	require.NotNil(t, h.Sandbox)
	require.Equal(t, "setuid", *h.Sandbox)
	require.NotNil(t, h.Tun)
	require.True(t, *h.Tun)
	require.NotNil(t, h.VHCI)
	require.True(t, *h.VHCI)
	require.NotNil(t, h.CloseFDs)
	require.True(t, *h.CloseFDs)
	require.NotNil(t, h.UseTmpDir)
	require.True(t, *h.UseTmpDir)
	require.NotNil(t, h.HandleSegv)
	require.False(t, *h.HandleSegv)
}

func TestResolveDefaultFile(t *testing.T) {
	tmp := t.TempDir()
	require.Equal(t, filepath.Join(tmp, "repro.c"), ResolveDefaultFile(tmp, ModeAuto, false))

	prog := filepath.Join(tmp, "repro.prog")
	require.NoError(t, os.WriteFile(prog, []byte("getpid()\n"), 0o644))
	require.Equal(t, prog, ResolveDefaultFile(tmp, ModeAuto, false))
	require.Equal(t, prog, ResolveDefaultFile(tmp, ModeSyz, false))

	syz := filepath.Join(tmp, "repro.syz")
	require.NoError(t, os.WriteFile(syz, []byte("getpid()\n"), 0o644))
	require.Equal(t, syz, ResolveDefaultFile(tmp, ModeSyz, false))
}
