package ruxos

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

var (
	hexLitRe       = regexp.MustCompile(`\b0x([0-9a-fA-F]+)([uUlL]*)\b`)
	defineGNURe    = regexp.MustCompile(`(#define _GNU_SOURCE\s*\n)`)
	procidDeclRe   = regexp.MustCompile(`(?m)^static unsigned long long procid;`)
	rArrDeclRe     = regexp.MustCompile(`(?m)^uint64_t r\[(\d+)\]\s*=\s*\{[^;]*\};`)
	executeOneRe   = regexp.MustCompile(`(?m)^(?:static\s+)?void execute_one\(void\)`)
	forIterRe      = regexp.MustCompile(`for\s*\([^)]*iter\+\+\)`)
	closeFdsDeclRe = regexp.MustCompile(`(?m)^static(?:\s+__attribute__\(\(unused\)\))?\s+void close_fds\(`)
	forkLoopMainRe = regexp.MustCompile(
		`(?s)for\s*\(\s*procid\s*=\s*0\s*;\s*procid\s*<\s*(\d+)\s*;\s*procid\+\+\s*\)\s*\{\s*` +
			`if\s*\(\s*fork\(\)\s*==\s*0\s*\)\s*\{([^{}]*)\}\s*\}\s*` +
			`(?:sleep\(\d+\);\s*)?`,
	)
)

// Prog2COpts holds all flags for `kia prog2c ruxos`.
type Prog2COpts struct {
	File         string
	Output       string
	Arch         string
	SyzkallerDir string
	Raw          bool
	NoFork       bool
	Fork         bool
	Threaded     bool
	NoThreaded   bool
	Repeat       int
	Procs        int
	Sandbox      string
	Segv         bool
	NoSegv       bool
	TmpDir       bool
	NoTmpDir     bool
	CloseFDs     bool
	NoCloseFDs   bool
	Enable       string
	Disable      string
}

func (t *Platform) newProg2CCommand(rt *platform.Runtime) *cobra.Command {
	o := &Prog2COpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags] [file] [-- extra-syz-prog2c-flags...]",
		Short: "Convert a RuxOS .prog/.syz program to standalone C with -no-fork and address relocation",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runProg2C(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"prog": "file",
	}))
	fs.StringVar(&o.File, "file", "", "input .prog or .syz file (alias: -prog)")
	fs.StringVar(&o.Output, "output", "", "output C file path, or '-' for stdout (default: <repro>/repro.c)")
	fs.StringVar(&o.Arch, "arch", "amd64", "target arch: amd64/x86_64, riscv64, or arm64/aarch64")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	fs.BoolVar(&o.Raw, "raw", false, "emit raw syz-prog2c output without RuxOS C post-processing")
	fs.BoolVar(&o.NoFork, "no-fork", true, "run iterations in-process / via pthreads in /tmp/syz.XXXXXX")
	fs.BoolVar(&o.Fork, "fork", false, "keep upstream fork()-based loop() and worker spawning")
	fs.BoolVar(&o.Threaded, "threaded", false, "enable threaded mode")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode")
	fs.IntVar(&o.Repeat, "repeat", 1, "repeat count (0 = infinite)")
	fs.IntVar(&o.Procs, "procs", 1, "number of parallel processes")
	fs.StringVar(&o.Sandbox, "sandbox", "", "sandbox mode")
	fs.BoolVar(&o.Segv, "segv", false, "catch and ignore SIGSEGV")
	fs.BoolVar(&o.NoSegv, "no-segv", false, "disable SIGSEGV handling")
	fs.BoolVar(&o.TmpDir, "tmpdir", false, "use temporary working directory")
	fs.BoolVar(&o.NoTmpDir, "no-tmpdir", false, "disable temporary working directory")
	fs.BoolVar(&o.CloseFDs, "close-fds", false, "enable close_fds feature")
	fs.BoolVar(&o.NoCloseFDs, "no-close-fds", false, "disable close_fds feature")
	fs.StringVar(&o.Enable, "enable", "", "syz-prog2c -enable feature list")
	fs.StringVar(&o.Disable, "disable", "", "syz-prog2c -disable feature list")
	return cmd
}

// FindCFunc locates the byte span [start, end) of a top-level C function matching headerRe
// using brace-depth counting that skips strings and comments.
func FindCFunc(src string, headerRe *regexp.Regexp) (start, end int, ok bool) {
	loc := headerRe.FindStringIndex(src)
	if loc == nil {
		return 0, 0, false
	}
	braceOpen := strings.IndexByte(src[loc[1]-1:], '{')
	if braceOpen < 0 {
		return 0, 0, false
	}
	braceOpen += loc[1] - 1
	depth := 0
	for i := braceOpen; i < len(src); i++ {
		ch := src[i]
		switch {
		case ch == '{':
			depth++
		case ch == '}':
			depth--
			if depth == 0 {
				return loc[0], i + 1, true
			}
		case ch == '"' || ch == '\'':
			quote := ch
			i++
			for i < len(src) && src[i] != quote {
				if src[i] == '\\' {
					i++
				}
				i++
			}
		case ch == '/' && i+1 < len(src) && src[i+1] == '/':
			nl := strings.IndexByte(src[i+2:], '\n')
			if nl < 0 {
				return 0, 0, false
			}
			i += 2 + nl
		case ch == '/' && i+1 < len(src) && src[i+1] == '*':
			endc := strings.Index(src[i+2:], "*/")
			if endc < 0 {
				return 0, 0, false
			}
			i += 2 + endc + 1
		}
	}
	return 0, 0, false
}

// PostprocessRuxOSC applies RuxOS DataOffset relocation (to 0x7f0000000000ul)
// and optional --no-fork transformation (sandbox shims, in-process loop(), and
// pthread_create multi-proc workers) to syz-prog2c output.
func PostprocessRuxOSC(text string, procs int, threaded, noFork bool) string {
	// Relocate syz-prog2c lower-half DataOffset region to 0x7f0000000000ul.
	const targetBase uint64 = 0x7F0000000000
	has64 := strings.Contains(text, "0x200000000000") || strings.Contains(text, "0x1ffffffff000")
	has32 := !has64 && strings.Contains(text, "mmap") && (strings.Contains(text, "0x20000000") || strings.Contains(text, "0x1ffff000"))
	if has64 || has32 {
		var origBase, lo, hi uint64
		if has64 {
			origBase, lo, hi = 0x200000000000, 0x1FFFF0000000, 0x200100000000
		} else {
			origBase, lo, hi = 0x20000000, 0x1FFF0000, 0x22000000
		}
		text = hexLitRe.ReplaceAllStringFunc(text, func(m string) string {
			sub := hexLitRe.FindStringSubmatch(m)
			val, err := strconv.ParseUint(sub[1], 16, 64)
			if err != nil || val < lo || val >= hi {
				return m
			}
			relocated := targetBase + (val - origBase)
			suffix := sub[2]
			if suffix == "" {
				suffix = "ul"
			}
			return fmt.Sprintf("0x%x%s", relocated, suffix)
		})
	}

	if !noFork {
		return text
	}

	for _, hdr := range []string{"<dirent.h>", "<pthread.h>", "<sys/stat.h>"} {
		if !strings.Contains(text, "#include "+hdr) {
			loc := defineGNURe.FindStringIndex(text)
			if loc != nil {
				text = text[:loc[1]] + "\n#include " + hdr + "\n" + text[loc[1]:]
			}
		}
	}

	if loc := procidDeclRe.FindStringIndex(text); loc != nil {
		text = text[:loc[0]] + "static __thread unsigned long long procid;" + text[loc[1]:]
	}

	rCount := 0
	rDeclMoved := ""
	if m := rArrDeclRe.FindStringSubmatchIndex(text); m != nil {
		rCount, _ = strconv.Atoi(text[m[2]:m[3]])
		if procs > 1 && !threaded {
			rDeclMoved = "static __thread " + text[m[0]:m[1]]
			text = text[:m[0]] + text[m[1]:]
		}
	}

	const baseDirDecl = "static char ruxos_base_dir[256] = \"/tmp\";\n"
	const ruxosUTD = baseDirDecl + `
static void use_temporary_dir(void)
{
  mkdir("/tmp", 0777);
  char tmpdir_template[] = "/tmp/syz.XXXXXX";
  char* tmpdir = mkdtemp(tmpdir_template);
  if (!tmpdir) {
    static unsigned long syz_tmp_seq;
    unsigned long id = __atomic_fetch_add(&syz_tmp_seq, 1, __ATOMIC_RELAXED);
    snprintf(tmpdir_template, sizeof(tmpdir_template), "/tmp/syz.%06lu",
             ((unsigned long)getpid() * 1000ul + id) % 1000000ul);
    mkdir(tmpdir_template, 0777);
    tmpdir = tmpdir_template;
  }
  chmod(tmpdir, 0777);
  if (chdir(tmpdir) == 0) {
    if (!getcwd(ruxos_base_dir, sizeof(ruxos_base_dir)))
      snprintf(ruxos_base_dir, sizeof(ruxos_base_dir), "%s", tmpdir);
  }
}`
	utdRe := regexp.MustCompile(`(?m)^static void use_temporary_dir\(void\)\s*\{`)
	mainRe := regexp.MustCompile(`(?m)^int main\(void\)\s*\{`)
	if s, e, ok := FindCFunc(text, utdRe); ok {
		text = text[:s] + ruxosUTD + text[e:]
	} else if ms, _, ok := FindCFunc(text, mainRe); ok {
		text = text[:ms] + baseDirDecl + "\n" + text[ms:]
	}

	for _, sbName := range []string{"do_sandbox_none", "do_sandbox_setuid", "do_sandbox_namespace"} {
		sbRe := regexp.MustCompile(fmt.Sprintf(`(?m)^static int %s\(void\)\s*\{`, sbName))
		if s, e, ok := FindCFunc(text, sbRe); ok {
			shim := fmt.Sprintf("static int %s(void)\n{\n  loop();\n  return 0;\n}", sbName)
			text = text[:s] + shim + text[e:]
		}
	}

	for _, fn := range []string{
		"sandbox_common_mount_tmpfs", "setup_gadgetfs", "setup_fusectl", "setup_binderfs",
		"sandbox_common", "wait_for_loop", "drop_caps", "remove_dir", "kill_and_wait",
		"setup_test", "close_fds", "sleep_ms", "current_time_ms",
	} {
		re := regexp.MustCompile(fmt.Sprintf(`(?m)^static (void|int|uint64_t|bool) (%s)\b`, fn))
		text = re.ReplaceAllString(text, "static __attribute__((unused)) $1 $2")
	}

	loopRe := regexp.MustCompile(`(?m)^static void loop\(void\)\s*\{`)
	if executeOneRe.MatchString(text) {
		if s, e, ok := FindCFunc(text, loopRe); ok {
			origLoop := text[s:e]
			if strings.Contains(origLoop, "fork()") {
				forHdr := "for (;; iter++)"
				if fm := forIterRe.FindString(origLoop); fm != "" {
					forHdr = fm
				}
				wantClose := strings.Contains(origLoop, "close_fds();") && closeFdsDeclRe.MatchString(text)
				var newLoop string
				if procs <= 1 {
					closeStmt := ""
					if wantClose {
						closeStmt = "    close_fds();\n"
					}
					newLoop = fmt.Sprintf(`static void ruxos_cleanup_dir(const char* dir)
{
  DIR* dp = opendir(dir);
  if (!dp)
    return;
  struct dirent* ep;
  while ((ep = readdir(dp)) != NULL) {
    if (strcmp(ep->d_name, ".") == 0 || strcmp(ep->d_name, "..") == 0)
      continue;
    char path[512];
    snprintf(path, sizeof(path), "%%s/%%s", dir, ep->d_name);
    struct stat st;
    if (lstat(path, &st) == 0 && S_ISDIR(st.st_mode))
      ruxos_cleanup_dir(path);
    else
      unlink(path);
  }
  closedir(dp);
  rmdir(dir);
}

static void loop(void)
{
  char base_dir[256];
  if (!getcwd(base_dir, sizeof(base_dir)))
    snprintf(base_dir, sizeof(base_dir), "%%s", ruxos_base_dir);
  int iter = 0;
  %s {
    char cwdbuf[300];
    snprintf(cwdbuf, sizeof(cwdbuf), "%%s/%%d", base_dir, iter %% 64);
    mkdir(cwdbuf, 0777);
    if (chdir(cwdbuf)) {
    }
    execute_one();
%s    if (chdir(base_dir)) {
    }
    ruxos_cleanup_dir(cwdbuf);
  }
}`, forHdr, closeStmt)
				} else {
					resetR := ""
					if rCount > 0 && !threaded {
						resetR = fmt.Sprintf(`    for (int k = 0; k < %d; k++) {
      if (r[k] != (uint64_t)-1 && r[k] >= 3 && r[k] < 1024)
        close((int)r[k]);
      r[k] = (uint64_t)-1;
    }
`, rCount)
					}
					rPrefix := ""
					if rDeclMoved != "" {
						rPrefix = rDeclMoved + "\n\n"
						rDeclMoved = ""
					}
					newLoop = fmt.Sprintf(`%sstatic void loop(void)
{
  int iter = 0;
  %s {
    if (chdir(ruxos_base_dir)) {
    }
    execute_one();
%s  }
}`, rPrefix, forHdr, resetR)
				}
				text = text[:s] + newLoop + text[e:]
			}
		}
	}
	if rDeclMoved != "" {
		if ms, _, ok := FindCFunc(text, mainRe); ok {
			text = text[:ms] + rDeclMoved + "\n\n" + text[ms:]
		}
	}

	if ms, me, ok := FindCFunc(text, mainRe); ok {
		mainBody := text[ms:me]
		if fm := forkLoopMainRe.FindStringSubmatchIndex(mainBody); fm != nil {
			nprocs, _ := strconv.Atoi(mainBody[fm[2]:fm[3]])
			inner := mainBody[fm[4]:fm[5]]
			hasUTD := strings.Contains(inner, "use_temporary_dir();")
			var entryLines []string
			for _, ln := range strings.Split(inner, "\n") {
				s := strings.TrimSpace(ln)
				if s != "" && s != "use_temporary_dir();" {
					entryLines = append(entryLines, s)
				}
			}
			entryStmt := "loop();"
			if len(entryLines) > 0 {
				entryStmt = strings.Join(entryLines, "\n  ")
			}
			workerHelper := fmt.Sprintf(`static void* ruxos_proc_worker(void* arg)
{
  procid = (unsigned long long)(uintptr_t)arg;
  %s
  return NULL;
}

`, entryStmt)
			utdPrefix := ""
			if hasUTD {
				utdPrefix = "use_temporary_dir();\n  "
			}
			replacement := fmt.Sprintf(`%spthread_t ruxos_workers[%d];
  unsigned long long ruxos_started = 0;
  for (procid = 0; procid < %d; procid++) {
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, 256 << 10);
    if (pthread_create(&ruxos_workers[ruxos_started], &attr, ruxos_proc_worker,
                       (void*)(uintptr_t)procid) == 0) {
      ruxos_started++;
    }
    pthread_attr_destroy(&attr);
  }
  if (ruxos_started == 0) {
    procid = 0;
    %s
  } else {
    for (unsigned long long i = 0; i < ruxos_started; i++)
      pthread_join(ruxos_workers[i], NULL);
  }
  `, utdPrefix, nprocs, nprocs, entryStmt)
			newMain := mainBody[:fm[0]] + replacement + mainBody[fm[1]:]
			text = text[:ms] + workerHelper + newMain + text[me:]
		}
	}

	return text
}

func (t *Platform) runProg2C(cmd *cobra.Command, rt *platform.Runtime, o *Prog2COpts, args []string) error {
	fs := cmd.Flags()
	dashIdx := cmd.ArgsLenAtDash()
	var positional, extraArgs []string
	if dashIdx >= 0 {
		positional = args[:dashIdx]
		extraArgs = args[dashIdx:]
	} else {
		positional = args
	}

	progFile := o.File
	if len(positional) > 1 {
		return proc.UsageError("expected at most 1 positional program file, got %d", len(positional))
	}
	if len(positional) == 1 {
		if progFile != "" {
			return proc.UsageError("cannot specify both -file and a positional file argument")
		}
		progFile = positional[0]
	}

	for _, ea := range extraArgs {
		if ea == "-build" || ea == "-build=true" || ea == "--build" || ea == "--build=true" {
			return proc.UsageError("-build is not supported directly; cross-compile and boot with 'kia exec ruxos'")
		}
	}

	_, syzArch, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	if progFile == "" {
		candProg := filepath.Join(paths.ReproDir, "repro.prog")
		if isRegularFile(candProg) {
			progFile = candProg
		} else {
			progFile = filepath.Join(paths.ReproDir, "repro.syz")
		}
	}
	if !isRegularFile(progFile) {
		return proc.UsageError("input program %q does not exist", progFile)
	}

	outFile := o.Output
	if outFile == "" {
		outFile = filepath.Join(paths.ReproDir, "repro.c")
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	return t.generateRuxOSC(cmd.Context(), rt, progFile, outFile, syzArch, syzDir, o, fs.Changed("repeat"), fs.Changed("procs"), fs.Changed("sandbox"), extraArgs)
}

func (t *Platform) generateRuxOSC(
	ctx context.Context,
	rt *platform.Runtime,
	progFile, outFile, syzArch, syzDir string,
	o *Prog2COpts,
	repeatChanged, procsChanged, sandboxChanged bool,
	extraArgs []string,
) error {
	hdr := &repro.HeaderOpts{}
	if parsed, err := repro.ParseHeaderFile(progFile); err == nil && parsed != nil {
		hdr = parsed
	}

	threaded := false
	if o.Threaded {
		threaded = true
	} else if o.NoThreaded {
		threaded = false
	} else if hdr.Threaded != nil {
		threaded = *hdr.Threaded
	}

	repeat := o.Repeat
	if !repeatChanged {
		if hdr.Repeat != nil {
			repeat = *hdr.Repeat
		} else {
			repeat = 1
		}
	}

	procs := o.Procs
	if !procsChanged {
		if hdr.Procs != nil && *hdr.Procs >= 1 {
			procs = *hdr.Procs
		} else {
			procs = 1
		}
	}
	if procs < 1 {
		return proc.UsageError("-procs must be >= 1 (got %d)", procs)
	}
	if procs > 1 && repeat == 1 {
		if !procsChanged {
			procs = 1
		} else {
			repeat = 2
		}
	}

	sandbox := o.Sandbox
	if !sandboxChanged && hdr.Sandbox != nil {
		sandbox = *hdr.Sandbox
	}
	segv := o.Segv
	if !o.Segv && !o.NoSegv && hdr.HandleSegv != nil {
		segv = *hdr.HandleSegv
	}
	tmpdir := o.TmpDir
	if !o.TmpDir && !o.NoTmpDir && hdr.UseTmpDir != nil {
		tmpdir = *hdr.UseTmpDir
	}
	closeFDs := o.CloseFDs
	if !o.CloseFDs && !o.NoCloseFDs && hdr.CloseFDs != nil {
		closeFDs = *hdr.CloseFDs
	}

	flags := []string{
		"-os=linux",
		"-arch=" + syzArch,
		"-repeat=" + strconv.Itoa(repeat),
		"-procs=" + strconv.Itoa(procs),
	}
	if threaded {
		flags = append(flags, "-threaded")
	}
	if sandbox != "" {
		flags = append(flags, "-sandbox="+sandbox)
	}
	if segv {
		flags = append(flags, "-segv")
	}
	if tmpdir {
		flags = append(flags, "-tmpdir")
	}
	if o.Disable != "" {
		flags = append(flags, "-disable="+o.Disable)
	} else if o.Enable != "" {
		flags = append(flags, "-enable="+o.Enable)
	} else if closeFDs {
		flags = append(flags, "-enable=close_fds")
	} else {
		flags = append(flags, "-enable=none")
	}
	flags = append(flags, extraArgs...)
	flags = append(flags, "-prog="+progFile)

	noFork := o.NoFork && !o.Fork

	if rt.DryRun {
		prog2cBin := filepath.Join(syzDir, "bin", "syz-prog2c")
		fmt.Fprintf(rt.Stdout, "[dry-run] %s (raw=%t, no-fork=%t) > %s\n", proc.FormatCommand(prog2cBin, flags), o.Raw, noFork, outFile)
		return nil
	}

	prog2cBin, err := syz.EnsureHostTool(ctx, rt.Runner, syzDir, syz.ToolProg2C, 8)
	if err != nil {
		return err
	}

	var rawBuf bytes.Buffer
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   prog2cBin,
		Args:   flags,
		Stdout: &rawBuf,
		Stderr: rt.Stderr,
	}); err != nil {
		return err
	}

	finalCode := rawBuf.String()
	if !o.Raw {
		finalCode = PostprocessRuxOSC(finalCode, procs, threaded, noFork)
	}

	if outFile == "-" {
		_, err = rt.Stdout.Write([]byte(finalCode))
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(outFile, []byte(finalCode), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stderr, "generated: %s\n", outFile)
	return nil
}
