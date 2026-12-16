package ruxos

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
	ruxRelSrcRe      = regexp.MustCompile(`/(crates|modules|api|ulib|apps)/(.+)$`)
	rustlibSrcRe     = regexp.MustCompile(`/rustlib/src/rust/(library/.+)$`)
	cargoRegSrcRe    = regexp.MustCompile(`/\.cargo/registry/src/[^/]+/(.+)$`)
	kasanPCLineRe    = regexp.MustCompile(`(?m)^KASAN: pc (0x[0-9a-fA-F]+)(?: (\([^\n]+\)))?[ \t]*$`)
	trapHdrRe        = regexp.MustCompile(`((?:Kernel #PF|#GP|Unhandled exception [^\n@]+) @ )(0x[0-9a-fA-F]+)(?: \()?`)
	trapFramePCRe    = regexp.MustCompile(`(?m)^([ \t]+)(rip|sepc|elr):\s*(0x[0-9a-fA-F]+)(,?)[ \t]*$`)
	titleLineRe      = regexp.MustCompile(`(?m)^TITLE:\s*(.+)$`)
	corruptedTrueRe  = regexp.MustCompile(`(?m)^CORRUPTED:\s*true\b`)
	kasanBlockRe     = regexp.MustCompile(
		`(?m)^BUG: KASAN: (heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)\n` +
			`KASAN: (read|write)(?: of size \d+)? at 0x[0-9a-fA-F]+\n` +
			`KASAN: pc (0x[0-9a-fA-F]+)(?: \(([^\n)]+)\))?`,
	)
	panicRe1         = regexp.MustCompile(`panicked at '([^']+)',\s*([^\n:]+):(\d+)`)
	panicRe2         = regexp.MustCompile(`panicked at ([^\n:]+):(\d+)(?::\d+)?:\n[ \t]*([^\n]+)`)
	syzfailLineRe    = regexp.MustCompile(`(?m)^SYZFAIL:\s*([^\n]+)`)
	addrNormRe       = regexp.MustCompile(`\b0x[0-9a-fA-F]{6,}\b`)
	numNormRe        = regexp.MustCompile(`\b[0-9]+\b`)
	stripTitleOnceRe = regexp.MustCompile(`(?m)^TITLE:\s*.+\n*`)
)

// SymbolizeOpts holds all flags for `kia symbolize ruxos`.
type SymbolizeOpts struct {
	LogFile      string
	KernelDir    string
	SourceDir    string
	Output       string
	OutDir       string
	Arch         string
	SyzkallerDir string
}

type dwarfFrame struct {
	Fn  string
	Loc string
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags] [logfile]",
		Short: "Clean, de-interleave SMP KASAN logs, demangle Rust symbols, and annotate DWARF frames",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runSymbolize(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel-dir": "kernel",
		"kernel-src": "sourcedir",
		"source":     "sourcedir",
		"outlog":     "output",
	}))
	fs.StringVar(&o.LogFile, "log", "", "input RuxOS serial or crash log (default: <repro>/kernel.log)")
	fs.StringVar(&o.KernelDir, "kernel", "", "RuxOS build directory or ELF path containing vmlinux/kernel.elf (alias: -kernel-dir)")
	fs.StringVar(&o.SourceDir, "sourcedir", "", "RuxOS source directory (aliases: -kernel-src, -source)")
	fs.StringVar(&o.Output, "output", "", "symbolized report file or '-' for stdout (default: <repro>/report, alias: -outlog)")
	fs.StringVar(&o.OutDir, "outdir", "", "optional directory for syz-symbolize per-crash artifacts")
	fs.StringVar(&o.Arch, "arch", "x86_64", "target architecture: x86_64, riscv64, or aarch64")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	return cmd
}

// DemangleRustSymbol demangles both Rust v0 (_R...) / Itanium (_ZN...) symbols
// via github.com/ianlancetaylor/demangle and legacy rustc `$LT$`/`$GT$`/`..` encodings.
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
	s = replaceDoubleDots(s)
	return s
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
	if m := ruxRelSrcRe.FindStringSubmatch(s); len(m) == 3 {
		return m[1] + "/" + m[2]
	}
	if m := rustlibSrcRe.FindStringSubmatch(s); len(m) == 2 {
		return m[1]
	}
	if m := cargoRegSrcRe.FindStringSubmatch(s); len(m) == 2 {
		return m[1]
	}
	return s
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts, args []string) error {
	_, syzArch, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	logPath := o.LogFile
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

	kernelArg := o.KernelDir
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	var explicitELF, kernelDir string
	if isRegularFile(kernelArg) {
		explicitELF, _ = realPathAbs(kernelArg)
		kernelDir = filepath.Dir(explicitELF)
	} else if isDir(kernelArg) {
		kernelDir, _ = realPathAbs(kernelArg)
	} else {
		return proc.UsageError("kernel path %q does not exist", kernelArg)
	}

	kernelSrc := o.SourceDir
	if kernelSrc == "" {
		kernelSrc = kernelDir
	} else {
		if !isDir(kernelSrc) {
			return proc.UsageError("kernel source directory %q does not exist", kernelSrc)
		}
		kernelSrc, _ = realPathAbs(kernelSrc)
	}

	outPath := o.Output
	if outPath == "" {
		outPath = filepath.Join(paths.ReproDir, "report")
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	tmpDir, err := os.MkdirTemp("", "kia-ruxos-sym-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	objDir := kernelDir
	var vmlinuxELF string
	if explicitELF != "" {
		vmlinuxELF = explicitELF
		linkDir := filepath.Join(tmpDir, "obj")
		_ = os.MkdirAll(linkDir, 0o755)
		_ = os.Symlink(vmlinuxELF, filepath.Join(linkDir, "vmlinux"))
		objDir = linkDir
	} else if isRegularFile(filepath.Join(kernelDir, "vmlinux")) {
		vmlinuxELF, _ = realPathAbs(filepath.Join(kernelDir, "vmlinux"))
	} else if isRegularFile(filepath.Join(kernelDir, "kernel.elf")) {
		vmlinuxELF = filepath.Join(kernelDir, "kernel.elf")
		linkDir := filepath.Join(tmpDir, "obj")
		_ = os.MkdirAll(linkDir, 0o755)
		_ = os.Symlink(vmlinuxELF, filepath.Join(linkDir, "vmlinux"))
		objDir = linkDir
	} else {
		return proc.UsageError("neither vmlinux nor kernel.elf found in %q", kernelDir)
	}

	cleanLog := filepath.Join(tmpDir, "kernel.clean.log")
	symbArgs := []string{
		"-os=linux",
		"-arch=" + syzArch,
		"-kernel_obj=" + objDir,
		"-kernel_src=" + kernelSrc,
	}
	if o.OutDir != "" {
		symbArgs = append(symbArgs, "-outdir="+o.OutDir)
	}
	symbArgs = append(symbArgs, cleanLog)

	if rt.DryRun {
		symBin := filepath.Join(syzDir, "bin", "syz-symbolize")
		fmt.Fprintf(rt.Stdout, "[dry-run] strip ANSI + de-interleave KASAN %s -> %s\n", logPath, cleanLog)
		fmt.Fprintf(rt.Stdout, "[dry-run] %s + Rust demangle + addr2line -> %s\n", proc.FormatCommand(symBin, symbArgs), outPath)
		return nil
	}

	symBin, err := syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolSymbolize, 8)
	if err != nil {
		return err
	}

	rawLogBytes, err := os.ReadFile(logPath)
	if err != nil {
		return err
	}
	cleanText := DeinterleaveKASAN(StripANSI(string(rawLogBytes)))
	if err := os.WriteFile(cleanLog, []byte(cleanText), 0o644); err != nil {
		return err
	}
	if o.OutDir != "" {
		if err := os.MkdirAll(o.OutDir, 0o755); err != nil {
			return err
		}
	}

	var rawOutBuf bytes.Buffer
	if err := rt.Runner.Run(cmd.Context(), proc.CmdSpec{
		Name:   symBin,
		Args:   symbArgs,
		Stdout: &rawOutBuf,
	}); err != nil {
		rawOutBuf.Reset()
		rawOutBuf.WriteString(cleanText)
	}

	finalReport := BuildRuxOSReport(cleanText, StripANSI(rawOutBuf.String()), vmlinuxELF, kernelSrc)
	if outPath == "-" {
		_, err = rt.Stdout.Write([]byte(finalReport))
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(outPath, []byte(finalReport), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stderr, "[symbolize] wrote symbolized report to %s\n", outPath)
	return nil
}

// BuildRuxOSReport annotates KASAN PCs, Kernel #PF/#GP traps, and TrapFrame PCs
// using llvm-addr2line/addr2line + Rust demangling and synthesizes a clean TITLE:.
func BuildRuxOSReport(cleanLog, rawReport, vmlinuxELF, kernelSrc string) string {
	srcPrefix := strings.TrimRight(kernelSrc, "/") + "/"
	addrTool := findAddr2line()
	cache := map[string][]dwarfFrame{}

	lookupFrames := func(pcHex string) []dwarfFrame {
		key := strings.ToLower(pcHex)
		if f, ok := cache[key]; ok {
			return f
		}
		if addrTool == "" || vmlinuxELF == "" {
			cache[key] = nil
			return nil
		}
		out, err := exec.Command(addrTool, "-f", "-i", "-C", "-e", vmlinuxELF, pcHex).Output()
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
			if strings.HasPrefix(fn, "ruxhal::kasan::") || strings.HasPrefix(fn, "__asan_") {
				continue
			}
			frames = append(frames, dwarfFrame{Fn: fn, Loc: shortenDwarfLoc(locRaw, srcPrefix)})
		}
		cache[key] = frames
		return frames
	}

	annotate := func(body string) string {
		body = kasanPCLineRe.ReplaceAllStringFunc(body, func(m string) string {
			sub := kasanPCLineRe.FindStringSubmatch(m)
			pc, existing := sub[1], sub[2]
			frames := lookupFrames(pc)
			if len(frames) == 0 {
				if existing != "" && len(existing) >= 2 {
					return fmt.Sprintf("KASAN: pc %s (%s)", pc, DemangleRustSymbol(existing[1:len(existing)-1]))
				}
				return m
			}
			head := fmt.Sprintf("KASAN: pc %s (%s at %s)", pc, frames[0].Fn, frames[0].Loc)
			if len(frames) == 1 {
				return head
			}
			var lines []string
			lines = append(lines, head)
			for _, f := range frames[1:] {
				lines = append(lines, fmt.Sprintf("  [inline] %s at %s", f.Fn, f.Loc))
			}
			return strings.Join(lines, "\n")
		})

		body = trapHdrRe.ReplaceAllStringFunc(body, func(m string) string {
			if strings.HasSuffix(m, " (") {
				return m
			}
			sub := trapHdrRe.FindStringSubmatch(m)
			frames := lookupFrames(sub[2])
			if len(frames) == 0 {
				return m
			}
			return fmt.Sprintf("%s%s (%s)", sub[1], sub[2], formatInlineChain(frames))
		})

		body = trapFramePCRe.ReplaceAllStringFunc(body, func(m string) string {
			sub := trapFramePCRe.FindStringSubmatch(m)
			indent, reg, pc, comma := sub[1], sub[2], sub[3], sub[4]
			frames := lookupFrames(pc)
			if len(frames) == 0 {
				return m
			}
			first := fmt.Sprintf("%s%s: %s%s // %s at %s", indent, reg, pc, comma, frames[0].Fn, frames[0].Loc)
			if len(frames) == 1 {
				return first
			}
			pad := strings.Repeat(" ", len(fmt.Sprintf("%s%s: %s%s ", indent, reg, pc, comma)))
			lines := []string{first}
			for _, f := range frames[1:] {
				lines = append(lines, fmt.Sprintf("%s// inlined in %s at %s", pad, f.Fn, f.Loc))
			}
			return strings.Join(lines, "\n")
		})
		return body
	}

	existingTitle := ""
	isCorrupted := corruptedTrueRe.MatchString(rawReport)
	hasKasanPC := kasanPCLineRe.MatchString(cleanLog)
	if tm := titleLineRe.FindStringSubmatch(rawReport); tm != nil && !isCorrupted {
		cand := DemangleRustSymbol(strings.TrimSpace(tm[1]))
		corruptTokens := []string{"ADDR.ADDR", "[37m", "[31m", "[32m", "[33m", "Page Fault: Access violation"}
		bad := false
		for _, tok := range corruptTokens {
			if strings.Contains(cand, tok) {
				bad = true
				break
			}
		}
		incompleteKasan := hasKasanPC && strings.HasPrefix(cand, "KASAN:") && !strings.Contains(cand, " in ")
		if cand != "" && !bad && !incompleteKasan {
			existingTitle = cand
		}
	}

	title := existingTitle
	reportBody := ""
	if existingTitle != "" {
		stripped := stripTitleOnceRe.ReplaceAllString(rawReport, "")
		reportBody = annotate(stripped)
	} else if km := kasanBlockRe.FindStringSubmatchIndex(cleanLog); km != nil {
		kind := cleanLog[km[2]:km[3]]
		rwRaw := cleanLog[km[4]:km[5]]
		rw := strings.ToUpper(rwRaw[:1]) + rwRaw[1:]
		pc := cleanLog[km[6]:km[7]]
		inlineSym := ""
		if km[8] >= 0 && km[9] >= 0 {
			inlineSym = cleanLog[km[8]:km[9]]
		}
		frames := lookupFrames(pc)
		fnPart := pc
		if len(frames) > 0 {
			fnPart = frames[0].Fn
		} else if inlineSym != "" {
			fnPart = DemangleRustSymbol(strings.SplitN(inlineSym, " at ", 2)[0])
		}
		var prefix string
		switch kind {
		case "heap-use-after-free":
			prefix = "KASAN: use-after-free " + rw
		case "heap-buffer-overflow":
			prefix = "KASAN: slab-out-of-bounds " + rw
		case "unallocated-memory-access":
			prefix = "KASAN: wild-memory-access " + rw
		default:
			if rw == "Write" {
				prefix = "KASAN: out-of-bounds Write"
			} else {
				prefix = "KASAN: invalid-access Read"
			}
		}
		if len(frames) > 0 || inlineSym != "" {
			title = fmt.Sprintf("%s in %s", prefix, fnPart)
		} else {
			title = fmt.Sprintf("%s at %s", prefix, pc)
		}
		lineStart := strings.LastIndexByte(cleanLog[:km[0]], '\n') + 1
		end := km[1] + 400
		if end > len(cleanLog) {
			end = len(cleanLog)
		}
		reportBody = annotate(cleanLog[lineStart:end])
	} else if pm1 := panicRe1.FindStringSubmatchIndex(cleanLog); pm1 != nil {
		reason := normalizePanicReason(cleanLog[pm1[2]:pm1[3]])
		shortPath := shortenPanicPath(cleanLog[pm1[4]:pm1[5]])
		title = fmt.Sprintf("panic: %s at %s:LINE", reason, shortPath)
		lineStart := strings.LastIndexByte(cleanLog[:pm1[0]], '\n') + 1
		reportBody = annotate(cleanLog[lineStart:])
	} else if pm2 := panicRe2.FindStringSubmatchIndex(cleanLog); pm2 != nil {
		shortPath := shortenPanicPath(cleanLog[pm2[2]:pm2[3]])
		reason := normalizePanicReason(cleanLog[pm2[6]:pm2[7]])
		title = fmt.Sprintf("panic: %s at %s:LINE", reason, shortPath)
		lineStart := strings.LastIndexByte(cleanLog[:pm2[0]], '\n') + 1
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

func formatInlineChain(frames []dwarfFrame) string {
	if len(frames) == 0 {
		return ""
	}
	head := fmt.Sprintf("%s at %s", frames[0].Fn, frames[0].Loc)
	if len(frames) == 1 {
		return head
	}
	parts := []string{head}
	for _, f := range frames[1:] {
		parts = append(parts, fmt.Sprintf("inlined in %s at %s", f.Fn, f.Loc))
	}
	return strings.Join(parts, "; ")
}

func normalizePanicReason(reason string) string {
	s := addrNormRe.ReplaceAllString(strings.TrimSpace(reason), "ADDR")
	return numNormRe.ReplaceAllString(s, "NUM")
}

func shortenPanicPath(filePath string) string {
	var parts []string
	for _, p := range strings.Split(strings.TrimSpace(filePath), "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) > 3 {
		parts = parts[len(parts)-3:]
	}
	return strings.Join(parts, "/")
}
