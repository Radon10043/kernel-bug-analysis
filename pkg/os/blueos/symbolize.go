package blueos

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/ianlancetaylor/demangle"
	"github.com/spf13/cobra"
)

var (
	rustHashSuffixRe = regexp.MustCompile(`::h[0-9a-fA-F]{16}$`)
	rustLegacyLtRe   = regexp.MustCompile(`(^|[:<,(\[&* ])_\$LT\$`)
	rustUnicodeEscRe = regexp.MustCompile(`\$u([0-9a-fA-F]{2,6})\$`)
	dwarfDiscrimRe   = regexp.MustCompile(`\s*\(discriminator\s+\d+\)\s*$`)
	blueosRelSrcRe   = regexp.MustCompile(`/(kernel|libs|example|shell|apps|build|external)/(.+)$`)
	rustlibSrcRe     = regexp.MustCompile(`/rustlib/src/rust/(library/.+)$`)
	cargoRegSrcRe    = regexp.MustCompile(`/\.cargo/registry/src/[^/]+/(.+)$`)
	dotDotPrefixRe   = regexp.MustCompile(`^(?:\.\./)+`)

	titleLineRe      = regexp.MustCompile(`(?m)^TITLE:\s*(.+)$`)
	corruptedTrueRe  = regexp.MustCompile(`(?m)^CORRUPTED:\s*true\b`)
	stripTitleOnceRe = regexp.MustCompile(`(?m)^TITLE:\s*.+\n*`)

	kasanHeadRe    = regexp.MustCompile(`(?m)^BUG: KASAN: ([^\n]+?) in (0x[0-9a-fA-F]+|\S+)(?: \([^\n]+\))?[ \t]*$`)
	kasanAccessRe  = regexp.MustCompile(`\b(Read|Write) of size \d+ at addr 0x[0-9a-fA-F]+`)
	kasanFreeRe    = regexp.MustCompile(`\bFree of addr 0x[0-9a-fA-F]+`)
	kasanTracePCRe = regexp.MustCompile(`(?m)^([ \t]*\[<(0x[0-9a-fA-F]+)>\])[ \t]*$`)
	unwindFrameRe  = regexp.MustCompile(`(?m)^([ \t]*\d+:[ \t]+)(0x[0-9a-fA-F]+)( - <unknown>)?[ \t]*$`)
	panicRe1       = regexp.MustCompile(`panicked at '([^']+)',\s*([^\n:]+):(\d+)`)
	panicRe2       = regexp.MustCompile(`panicked at ([^\n:]+):(\d+)(?::\d+)?:\n[ \t]*([^\n]+)`)
	panicRe3       = regexp.MustCompile(`panicked at ([^\n:]+):(\d+)(?::\d+)?`)
	oopsLineRe     = regexp.MustCompile(`(?m)^Oops:\s*([^\n]+)`)
	trapLineRe     = regexp.MustCompile(`Unexpected trap[^\n]*`)
	epcFieldRe     = regexp.MustCompile(`\b(mepc|sepc|epc)([:=]\s*)(?:0x)?([0-9a-fA-F]+)`)
	mcauseFieldRe  = regexp.MustCompile(`\bmcause[:=]\s*(?:0x)?([0-9a-fA-F]+|\d+)`)
	raFieldRe      = regexp.MustCompile(`\bra[:=]\s*(?:0x)?([0-9a-fA-F]+)`)
	armAbortRe     = regexp.MustCompile(`(?m)^.*((?:Data|Instruction) Abort[^\n]*|Stack Pointer Alignment exception|SError interrupt)`)
	syzfailLineRe  = regexp.MustCompile(`(?m)^SYZFAIL:\s*([^\n]+)`)
)

// SymbolizeOpts holds all flags for `kia symbolize blueos`.
type SymbolizeOpts struct {
	platform.CommonSymbolizeOpts
}

type dwarfFrame struct {
	Fn  string
	Loc string
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "blueos [flags] [logfile]",
		Short: "Clean and symbolize a BlueOS serial, panic, trap, or KASAN crash log",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runSymbolize(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source":     "sourcedir",
		"kernel-src": "sourcedir",
		"kernel":     "objdir",
		"kernel-dir": "objdir",
		"kernel-obj": "objdir",
	}))
	platform.BindCommonSymbolizeFlags(fs, &o.CommonSymbolizeOpts, platform.CommonSymbolizeOpts{
		Arch: "riscv64",
	})
	return cmd
}

// DemangleRustSymbol demangles Rust v0 (_R...) and Itanium (_ZN...) symbols
// and strips trailing rustc hash suffixes (::h<16hex>).
func DemangleRustSymbol(sym string) string {
	s := strings.TrimSpace(sym)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "_R") || strings.HasPrefix(s, "_ZN") || strings.HasPrefix(s, "__ZN") {
		if d, err := demangle.ToString(s); err == nil && d != "" {
			s = d
		}
	}
	s = rustHashSuffixRe.ReplaceAllString(s, "")
	if !strings.Contains(s, "$LT$") && !strings.Contains(s, "$u") && !strings.Contains(s, "$C$") && !strings.Contains(s, "..") {
		return s
	}
	s = rustLegacyLtRe.ReplaceAllString(s, "${1}<")
	repls := [][2]string{
		{"$SP$", "@"},
		{"$BP$", "*"},
		{"$RF$", "&"},
		{"$LT$", "<"},
		{"$GT$", ">"},
		{"$LP$", "("},
		{"$RP$", ")"},
		{"$C$", ","},
	}
	for _, r := range repls {
		s = strings.ReplaceAll(s, r[0], r[1])
	}
	s = rustUnicodeEscRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := rustUnicodeEscRe.FindStringSubmatch(m)
		if cp, err := strconv.ParseInt(sub[1], 16, 32); err == nil {
			return string(rune(cp))
		}
		return m
	})
	return replaceDoubleDots(s)
}

func replaceDoubleDots(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '.' && s[i+1] == '.' {
			prevDot := i > 0 && s[i-1] == '.'
			nextDot := i+2 < len(s) && s[i+2] == '.'
			if !prevDot && !nextDot {
				b.WriteString("::")
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func shortenDwarfLoc(loc, kernelSrcPrefix string) string {
	s := dwarfDiscrimRe.ReplaceAllString(strings.TrimSpace(loc), "")
	if kernelSrcPrefix != "" && strings.HasPrefix(s, kernelSrcPrefix) {
		return strings.TrimPrefix(s, kernelSrcPrefix)
	}
	if m := blueosRelSrcRe.FindStringSubmatch(s); len(m) == 3 {
		return m[1] + "/" + m[2]
	}
	if m := rustlibSrcRe.FindStringSubmatch(s); len(m) == 2 {
		return m[1]
	}
	if m := cargoRegSrcRe.FindStringSubmatch(s); len(m) == 2 {
		return m[1]
	}
	return dotDotPrefixRe.ReplaceAllString(s, "")
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts, args []string) error {
	archInfo, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	logPath := o.Log
	if len(args) == 1 {
		if logPath != "" {
			return proc.UsageError("cannot specify both -log and a positional logfile")
		}
		logPath = args[0]
	}
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}
	if !isRegularFile(logPath) {
		return proc.UsageError("kernel log %q does not exist", logPath)
	}

	objArg := o.ObjDir
	if objArg == "" {
		objArg = paths.KernelDir
	}
	var kernelELF, kernelDir string
	if isRegularFile(objArg) {
		kernelELF, _ = realPathAbs(objArg)
		kernelDir = filepath.Dir(kernelELF)
	} else if isDir(objArg) {
		kernelDir, _ = realPathAbs(objArg)
		cand := filepath.Join(kernelDir, "kernel.all")
		if isRegularFile(cand) {
			kernelELF = cand
		}
	} else {
		return proc.UsageError("kernel path %q does not exist", objArg)
	}
	if kernelELF == "" {
		return proc.UsageError("kernel.all not found in %q (build with 'kia build blueos' or pass -objdir <elf>)", kernelDir)
	}

	kernelSrc := o.SourceDir
	if kernelSrc == "" {
		if isBlueOSSourceTree(kernelDir) {
			kernelSrc = kernelDir
		} else if isBlueOSSourceTree(paths.KernelDir) {
			kernelSrc, _ = realPathAbs(paths.KernelDir)
		} else {
			kernelSrc = kernelDir
		}
	} else {
		if !isDir(kernelSrc) {
			return proc.UsageError("kernel source directory %q does not exist", kernelSrc)
		}
		kernelSrc, _ = realPathAbs(kernelSrc)
	}

	outDir := o.OutDir
	if outDir == "" {
		outDir = filepath.Join(paths.ReproDir, "symbolize")
	}
	outLog := o.OutLog
	if outLog == "" {
		outLog = filepath.Join(paths.ReproDir, "report")
	}
	useOutDir := cmd.Flags().Changed("outdir")
	if o.Output != "" {
		outLog = o.Output
	}

	syzDir := o.Syzkaller
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	tmpDir, err := os.MkdirTemp("", "kia-blueos-sym-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	objDir := kernelDir
	if filepath.Base(kernelELF) != "kernel.all" {
		linkDir := filepath.Join(tmpDir, "obj")
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			return err
		}
		if err := os.Symlink(kernelELF, filepath.Join(linkDir, "kernel.all")); err != nil {
			return err
		}
		objDir = linkDir
	}

	cleanLogPath := filepath.Join(tmpDir, "kernel.clean.log")
	symbArgs := []string{
		"-os=blueos",
		"-arch=" + archInfo.Syz,
		"-kernel_obj=" + objDir,
		"-kernel_src=" + kernelSrc,
	}
	if useOutDir && outDir != "" {
		symbArgs = append(symbArgs, "-outdir="+outDir)
	}
	symbArgs = append(symbArgs, cleanLogPath)

	if rt.DryRun {
		symBin := filepath.Join(syzDir, "bin", "syz-symbolize")
		fmt.Fprintf(rt.Stdout, "[dry-run] clean ANSI/CR %s -> %s\n", logPath, cleanLogPath)
		fmt.Fprintf(rt.Stdout, "[dry-run] %s + Rust demangle + addr2line -> %s\n", proc.FormatCommand(symBin, symbArgs), outLog)
		return nil
	}

	rawLogBytes, err := os.ReadFile(logPath)
	if err != nil {
		return err
	}
	cleanText := string(syz.CleanLog(rawLogBytes))
	if err := os.WriteFile(cleanLogPath, []byte(cleanText), 0o644); err != nil {
		return err
	}
	if useOutDir && outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return err
		}
	}

	var rawOutBuf bytes.Buffer
	if symBin, serr := syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolSymbolize, 8); serr == nil {
		if rerr := rt.Runner.Run(cmd.Context(), proc.CmdSpec{
			Name:   symBin,
			Args:   symbArgs,
			Stdout: &rawOutBuf,
		}); rerr != nil {
			rawOutBuf.Reset()
			rawOutBuf.WriteString(cleanText)
		}
	} else {
		rawOutBuf.WriteString(cleanText)
	}

	finalReport := BuildBlueOSReport(cleanText, string(syz.CleanLog(rawOutBuf.Bytes())), kernelELF, kernelSrc)
	if outLog == "-" {
		_, err = rt.Stdout.Write([]byte(finalReport))
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outLog), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(outLog, []byte(finalReport), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stderr, "[symbolize] wrote symbolized report to %s\n", outLog)
	return nil
}

// BuildBlueOSReport resolves BlueOS KASAN trace PCs, rsrt unwinding frames, and
// RISC-V trap PCs via llvm-addr2line/addr2line + Rust demangling, and produces
// a clean TITLE: header matching syzkaller's pkg/report/blueos.go format.
func BuildBlueOSReport(cleanLog, rawReport, kernelELF, kernelSrc string) string {
	srcPrefix := strings.TrimRight(kernelSrc, "/") + "/"
	addrTool := findSymbolizerTool(os.Getenv("PATH"))
	cache := map[string][]dwarfFrame{}

	lookupFrames := func(pcHex string) []dwarfFrame {
		key := strings.ToLower(pcHex)
		if f, ok := cache[key]; ok {
			return f
		}
		if addrTool == "" || kernelELF == "" {
			cache[key] = nil
			return nil
		}
		out, err := exec.Command(addrTool, "-f", "-i", "-C", "-e", kernelELF, pcHex).Output()
		if err != nil {
			cache[key] = nil
			return nil
		}
		var lines []string
		for _, ln := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if s := strings.TrimSpace(ln); s != "" {
				lines = append(lines, s)
			}
		}
		var frames []dwarfFrame
		for i := 0; i+1 < len(lines); i += 2 {
			fnRaw, locRaw := lines[i], lines[i+1]
			if fnRaw == "??" || strings.HasPrefix(locRaw, "??") {
				continue
			}
			fn := DemangleRustSymbol(fnRaw)
			loc := shortenDwarfLoc(locRaw, srcPrefix)
			if isSanitizerInternalFrame(fn, loc) {
				continue
			}
			frames = append(frames, dwarfFrame{Fn: fn, Loc: loc})
		}
		cache[key] = frames
		return frames
	}

	annotate := func(body string) string {
		body = kasanHeadRe.ReplaceAllStringFunc(body, func(m string) string {
			sub := kasanHeadRe.FindStringSubmatch(m)
			if len(sub) < 3 || !strings.HasPrefix(sub[2], "0x") {
				return m
			}
			frames := lookupFrames(sub[2])
			if len(frames) == 0 {
				return m
			}
			return fmt.Sprintf("BUG: KASAN: %s in %s (%s)", sub[1], frames[0].Fn, frames[0].Loc)
		})

		body = kasanTracePCRe.ReplaceAllStringFunc(body, func(m string) string {
			sub := kasanTracePCRe.FindStringSubmatch(m)
			frames := lookupFrames(sub[2])
			if len(frames) == 0 {
				return m
			}
			return fmt.Sprintf("%s (%s at %s)", sub[1], frames[0].Fn, frames[0].Loc)
		})

		body = unwindFrameRe.ReplaceAllStringFunc(body, func(m string) string {
			sub := unwindFrameRe.FindStringSubmatch(m)
			frames := lookupFrames(sub[2])
			if len(frames) == 0 {
				return m
			}
			return fmt.Sprintf("%s%s - %s at %s", sub[1], sub[2], frames[0].Fn, frames[0].Loc)
		})

		return body
	}

	existingTitle := ""
	isCorrupted := corruptedTrueRe.MatchString(rawReport)
	if tm := titleLineRe.FindStringSubmatch(rawReport); tm != nil && !isCorrupted {
		cand := DemangleRustSymbol(strings.TrimSpace(tm[1]))
		if cand != "" && !strings.Contains(cand, "[31m") && !strings.Contains(cand, "[0m") {
			existingTitle = cand
		}
	}

	title := existingTitle
	reportBody := ""
	if existingTitle != "" {
		stripped := stripTitleOnceRe.ReplaceAllString(rawReport, "")
		reportBody = annotate(stripped)
	} else if km := kasanHeadRe.FindStringSubmatchIndex(cleanLog); km != nil {
		kind := strings.TrimSpace(cleanLog[km[2]:km[3]])
		loc := strings.TrimSpace(cleanLog[km[4]:km[5]])
		chunk := cleanLog[km[0]:]
		title = buildBlueOSKasanTitle(kind, loc, chunk, lookupFrames)
		lineStart := strings.LastIndexByte(cleanLog[:km[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if pm1 := panicRe1.FindStringSubmatchIndex(cleanLog); pm1 != nil {
		reason := strings.TrimSpace(cleanLog[pm1[2]:pm1[3]])
		shortPath := shortenPanicPath(cleanLog[pm1[4]:pm1[5]])
		lineNo := strings.TrimSpace(cleanLog[pm1[6]:pm1[7]])
		title = fmt.Sprintf("panic: %s at %s:%s", reason, shortPath, lineNo)
		lineStart := strings.LastIndexByte(cleanLog[:pm1[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if pm2 := panicRe2.FindStringSubmatchIndex(cleanLog); pm2 != nil {
		shortPath := shortenPanicPath(cleanLog[pm2[2]:pm2[3]])
		lineNo := strings.TrimSpace(cleanLog[pm2[4]:pm2[5]])
		reason := strings.TrimSpace(cleanLog[pm2[6]:pm2[7]])
		title = fmt.Sprintf("panic: %s at %s:%s", reason, shortPath, lineNo)
		lineStart := strings.LastIndexByte(cleanLog[:pm2[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if tm := trapLineRe.FindStringIndex(cleanLog); tm != nil {
		chunk := cleanLog[tm[0]:]
		title = buildBlueOSTrapTitle(chunk, lookupFrames)
		lineStart := strings.LastIndexByte(cleanLog[:tm[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if om := oopsLineRe.FindStringSubmatchIndex(cleanLog); om != nil {
		msg := strings.TrimSpace(cleanLog[om[2]:om[3]])
		title = fmt.Sprintf("panic: %s", msg)
		lineStart := strings.LastIndexByte(cleanLog[:om[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if pm3 := panicRe3.FindStringSubmatchIndex(cleanLog); pm3 != nil {
		shortPath := shortenPanicPath(cleanLog[pm3[2]:pm3[3]])
		lineNo := strings.TrimSpace(cleanLog[pm3[4]:pm3[5]])
		title = fmt.Sprintf("panic at %s:%s", shortPath, lineNo)
		lineStart := strings.LastIndexByte(cleanLog[:pm3[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if am := armAbortRe.FindStringSubmatchIndex(cleanLog); am != nil {
		title = "panic: " + strings.TrimSpace(cleanLog[am[2]:am[3]])
		lineStart := strings.LastIndexByte(cleanLog[:am[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if sfm := syzfailLineRe.FindStringSubmatchIndex(cleanLog); sfm != nil {
		title = "SYZFAIL: " + strings.TrimSpace(cleanLog[sfm[2]:sfm[3]])
		lineStart := strings.LastIndexByte(cleanLog[:sfm[0]], '\n') + 1
		reportBody = cleanLog[lineStart:]
	} else {
		reportBody = annotate(rawReport)
	}

	if title != "" {
		return fmt.Sprintf("TITLE: %s\n\n%s\n", title, strings.TrimSpace(reportBody))
	}
	if strings.TrimSpace(reportBody) != "" {
		return strings.TrimRight(reportBody, "\n") + "\n"
	}
	return rawReport
}

func buildBlueOSKasanTitle(kind, loc, chunk string, lookup func(string) []dwarfFrame) string {
	access := "Read"
	if am := kasanAccessRe.FindStringSubmatch(chunk); am != nil {
		access = am[1]
	}
	isFree := kind == "double-free" || kind == "invalid-free" || kasanFreeRe.MatchString(chunk)
	var prefix string
	switch kind {
	case "heap-use-after-free", "use-after-free":
		prefix = "KASAN: use-after-free " + access
	case "heap-out-of-bounds", "slab-out-of-bounds":
		prefix = "KASAN: slab-out-of-bounds " + access
	case "double-free":
		prefix = "KASAN: double-free or invalid-free"
	case "invalid-free":
		prefix = "KASAN: invalid-free"
	case "invalid-access":
		if access == "Write" {
			prefix = "KASAN: wild-memory-access Write"
		} else {
			prefix = "KASAN: invalid-access Read"
		}
	default:
		if isFree {
			prefix = "KASAN: invalid-free"
		} else {
			prefix = "KASAN: " + kind + " " + access
		}
	}
	if strings.HasPrefix(loc, "0x") {
		if frames := lookup(loc); len(frames) > 0 {
			return fmt.Sprintf("%s in %s", prefix, frames[0].Fn)
		}
		return fmt.Sprintf("%s at %s", prefix, loc)
	}
	return fmt.Sprintf("%s in %s", prefix, DemangleRustSymbol(loc))
}

func buildBlueOSTrapTitle(chunk string, lookup func(string) []dwarfFrame) string {
	var epc, cause, ra string
	if m := epcFieldRe.FindStringSubmatch(chunk); m != nil {
		epc = m[3]
	}
	if m := mcauseFieldRe.FindStringSubmatch(chunk); m != nil {
		cause = m[1]
	}
	if m := raFieldRe.FindStringSubmatch(chunk); m != nil {
		ra = m[1]
	}
	if epc != "" {
		if frames := lookup("0x" + epc); len(frames) > 0 {
			if cause != "" {
				return fmt.Sprintf("panic: Unexpected trap (mcause %s) in %s", cause, frames[0].Fn)
			}
			return fmt.Sprintf("panic: Unexpected trap in %s", frames[0].Fn)
		}
		if cause != "" {
			return fmt.Sprintf("panic: Unexpected trap (mcause %s) at 0x%s", cause, epc)
		}
		return fmt.Sprintf("panic: Unexpected trap at 0x%s", epc)
	}
	if ra != "" {
		return fmt.Sprintf("panic: Unexpected trap at 0x%s", ra)
	}
	return "panic: Unexpected trap"
}

func isSanitizerInternalFrame(fn, loc string) bool {
	return strings.HasSuffix(loc, "/kasan.rs") ||
		loc == "kasan.rs" ||
		strings.Contains(loc, "/sanitizer/") ||
		strings.HasPrefix(fn, "__asan_") ||
		strings.Contains(fn, "kasan_report") ||
		strings.Contains(fn, "report_bad_access") ||
		strings.Contains(fn, "report_invalid_free")
}

func shortenPanicPath(filePath string) string {
	cleaned := dotDotPrefixRe.ReplaceAllString(strings.TrimSpace(filePath), "")
	var parts []string
	for _, p := range strings.Split(cleaned, "/") {
		if p != "" && p != "." && p != ".." {
			parts = append(parts, p)
		}
	}
	if len(parts) > 3 {
		parts = parts[len(parts)-3:]
	}
	return strings.Join(parts, "/")
}
