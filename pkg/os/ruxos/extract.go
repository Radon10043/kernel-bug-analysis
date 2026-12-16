package ruxos

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

var (
	ruxANSIRe      = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	ruxExecHdrRe   = regexp.MustCompile(`^(?:([0-9a-zA-Z.]+)\s+ago:\s+)?(?:\[\d{4}/\d{2}/\d{2}\s+\d{2}:\d{2}:\d{2}\]\s+)?executing program (\d+)(?:\s*\(id=(\d+)\))?:\s*$`)
	ruxAxlogRe     = regexp.MustCompile(`^\[(\d+\.\d+)\s+(?:(\d+:\d+)\s+)?([A-Za-z0-9_:]+:\d+)\]\s*(.*)$`)
	ruxCallNameRe  = regexp.MustCompile(`^(?:r\d+\s*=\s*)?([A-Za-z0-9_$]+)\s*\(`)
	ruxDurTokRe    = regexp.MustCompile(`(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)`)
	ruxLogNumRe    = regexp.MustCompile(`^log(\d+)$`)
	ruxCrashMiscRe = regexp.MustCompile(`^(?:call_num=|slot=|\(errno )`)

	cleanKasanBlockRe = regexp.MustCompile(
		`(?m)^BUG: KASAN: (?:heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)\n` +
			`KASAN: (?:read|write)(?: of size \d+)? at 0x[0-9a-fA-F]+\n` +
			`KASAN: pc 0x[0-9a-fA-F]+(?: \([^\n]+\))?\n` +
			`KASAN: shadow 0x[0-9a-fA-F]+`,
	)

	kasanChunkRes = []*regexp.Regexp{
		regexp.MustCompile(`BUG: KASAN: `),
		regexp.MustCompile(`(heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)`),
		regexp.MustCompile(`\n?KASAN: `),
		regexp.MustCompile(`(read|write)`),
		regexp.MustCompile(`(?: of size )?`),
		regexp.MustCompile(`(\d+)?`),
		regexp.MustCompile(` at `),
		regexp.MustCompile(`(0x[0-9a-fA-F]{16})`),
		regexp.MustCompile(`\n?KASAN: pc `),
		regexp.MustCompile(`(0x[0-9a-fA-F]{16})(?:\s*(\([^)\n]+\)))?`),
		regexp.MustCompile(`\n?KASAN: shadow `),
		regexp.MustCompile(`(0x[0-9a-fA-F]{16})`),
	}
)

// ExtractOpts holds all flags for `kia extract ruxos`.
type ExtractOpts struct {
	File       string
	Count      int
	ScanAll    bool
	Last       bool
	ProgID     int
	ProcID     int
	Output     string
	OutDir     string
	AllProcs   bool
	WithHeader bool
	Quiet      bool
}

type ruxProgEntry struct {
	Index      int
	LogName    string
	Ago        string
	AgoSeconds float64
	HasAgo     bool
	Proc       int
	ProgID     int
	HasID      bool
	Lines      []string
	Calls      []string
}

func (e ruxProgEntry) Text() string {
	if len(e.Lines) == 0 {
		return ""
	}
	return strings.Join(e.Lines, "\n") + "\n"
}

func (t *Platform) newExtractCommand(rt *platform.Runtime) *cobra.Command {
	o := &ExtractOpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags] [target]",
		Short: "Strip ANSI/spam, de-interleave SMP KASAN logs, and extract candidate RuxOS .prog files",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runExtract(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"log": "file",
	}))
	fs.StringVar(&o.File, "file", "", "crash log file or crash directory (alias: -log)")
	fs.IntVar(&o.Count, "count", 8, "number of recent executing programs to display")
	fs.BoolVar(&o.ScanAll, "scan-all", false, "scan all log0..logN files when target is a crash directory")
	fs.BoolVar(&o.Last, "last", false, "select the final executed program before the crash")
	fs.IntVar(&o.ProgID, "id", -1, "select the executed program matching (id=ID)")
	fs.IntVar(&o.ProcID, "proc", -1, "select the latest executed program on proc P")
	fs.StringVar(&o.Output, "output", "", "write selected program to FILE, or '-' for stdout")
	fs.StringVar(&o.OutDir, "out-dir", "", "dump latest program per active proc into DIR")
	fs.BoolVar(&o.AllProcs, "all-procs", false, "include stale ephemeral proc IDs (>=32) with -out-dir")
	fs.BoolVar(&o.WithHeader, "with-header", false, "prepend a RuxOS '# {...}' option header")
	fs.BoolVar(&o.Quiet, "quiet", false, "suppress summary output when extracting")
	return cmd
}

// StripANSI removes carriage returns and ANSI CSI escape sequences.
func StripANSI(raw string) string {
	return ruxANSIRe.ReplaceAllString(strings.ReplaceAll(raw, "\r", ""), "")
}

// DeinterleaveKASAN reconstructs SMP-interleaved `BUG: KASAN:` / `KASAN: read|write` /
// `KASAN: pc` / `KASAN: shadow` lines back into a clean contiguous 4-line KASAN block.
func DeinterleaveKASAN(text string) string {
	const marker = "BUG: KASAN:"
	pos := strings.Index(text, marker)
	if pos < 0 {
		return text
	}
	winEnd := pos + 1600
	if winEnd > len(text) {
		winEnd = len(text)
	}
	window := text[pos:winEnd]
	if cleanKasanBlockRe.MatchString(window) {
		return text
	}

	type span struct{ s, e int }
	var spans []span
	vals := make([][]string, 0, len(kasanChunkRes))
	cur := 0
	for _, pat := range kasanChunkRes {
		loc := pat.FindStringSubmatchIndex(window[cur:])
		if loc == nil {
			return text
		}
		absStart, absEnd := cur+loc[0], cur+loc[1]
		if absStart != absEnd {
			spans = append(spans, span{absStart, absEnd})
		}
		sub := make([]string, len(loc)/2)
		for i := 0; i < len(loc); i += 2 {
			if loc[i] >= 0 && loc[i+1] >= 0 {
				sub[i/2] = window[cur+loc[i] : cur+loc[i+1]]
			}
		}
		vals = append(vals, sub)
		cur = absEnd
	}

	kind := vals[1][1]
	rw := vals[3][1]
	sizePart := ""
	if vals[4][0] != "" && vals[5][1] != "" {
		sizePart = " of size " + vals[5][1]
	}
	addr := vals[7][1]
	pc := vals[9][1]
	symPart := ""
	if len(vals[9]) > 2 && vals[9][2] != "" {
		symPart = " " + vals[9][2]
	}
	shadow := vals[11][1]

	rebuilt := fmt.Sprintf("\nBUG: KASAN: %s\nKASAN: %s%s at %s\nKASAN: pc %s%s\nKASAN: shadow %s\n",
		kind, rw, sizePart, addr, pc, symPart, shadow)

	lastEnd := spans[len(spans)-1].e
	remTail := window[lastEnd:]
	extraFrag := ""
	if idx := strings.IndexByte(remTail, '['); idx > 0 {
		trimmed := strings.TrimLeft(remTail[:idx], " \t\n")
		if !strings.HasPrefix(trimmed, "KASAN:") && !strings.HasPrefix(trimmed, "BUG:") {
			extraFrag = remTail[:idx]
			lastEnd += idx
		}
	}

	var left strings.Builder
	prev := 0
	for _, sp := range spans {
		left.WriteString(window[prev:sp.s])
		prev = sp.e
	}
	left.WriteString(extraFrag)
	leftStr := regexp.MustCompile(`\n{2,}`).ReplaceAllString(left.String(), "\n")
	return text[:pos] + leftStr + rebuilt + window[lastEnd:] + text[winEnd:]
}

func parseRuxLogFile(path string) (entries []ruxProgEntry, crashLines []string, spamCount int, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, 0, err
	}
	cleaned := DeinterleaveKASAN(StripANSI(string(raw)))
	const consoleMarker = "kernel console output (not intermixed with test programs):"
	progSection := cleaned
	consoleSection := cleaned
	hasMarker := false
	if idx := strings.Index(cleaned, consoleMarker); idx >= 0 {
		progSection = cleaned[:idx]
		consoleSection = cleaned[idx+len(consoleMarker):]
		hasMarker = true
	}

	logName := filepath.Base(path)
	var curHdr *ruxProgEntry
	flush := func() {
		if curHdr == nil {
			return
		}
		lines := curHdr.Lines
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) > 0 {
			curHdr.Lines = lines
			for _, ln := range lines {
				if cm := ruxCallNameRe.FindStringSubmatch(strings.TrimSpace(ln)); len(cm) == 2 {
					curHdr.Calls = append(curHdr.Calls, cm[1])
				}
			}
			curHdr.Index = len(entries)
			entries = append(entries, *curHdr)
		}
		curHdr = nil
	}

	for _, line := range strings.Split(progSection, "\n") {
		s := strings.TrimSpace(line)
		if hm := ruxExecHdrRe.FindStringSubmatch(s); hm != nil {
			flush()
			procNum, _ := strconv.Atoi(hm[2])
			agoSec, hasAgo := parseAgoDuration(hm[1])
			ent := &ruxProgEntry{
				LogName:    logName,
				Ago:        hm[1],
				AgoSeconds: agoSec,
				HasAgo:     hasAgo,
				Proc:       procNum,
			}
			if hm[3] != "" {
				ent.ProgID, _ = strconv.Atoi(hm[3])
				ent.HasID = true
			}
			curHdr = ent
			continue
		}
		if curHdr != nil {
			if s == "" || ruxAxlogRe.MatchString(s) ||
				strings.HasPrefix(s, "BUG: KASAN:") || strings.HasPrefix(s, "KASAN: ") ||
				strings.HasPrefix(s, "SYZFAIL:") || strings.HasPrefix(s, "last executing test programs:") {
				flush()
				continue
			}
			curHdr.Lines = append(curHdr.Lines, line)
		}
	}
	flush()

	inTrapframe := false
	inPanic := false
	for _, line := range strings.Split(consoleSection, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s == "last executing test programs:" {
			continue
		}
		if !hasMarker && (ruxExecHdrRe.MatchString(s) || ruxCallNameRe.MatchString(s)) {
			continue
		}
		if inTrapframe {
			crashLines = append(crashLines, line)
			if s == "}" {
				inTrapframe = false
			}
			continue
		}
		if axm := ruxAxlogRe.FindStringSubmatch(s); axm != nil {
			body := strings.TrimSpace(axm[4])
			if strings.Contains(body, "panicked at ") {
				crashLines = append(crashLines, s)
				inPanic = true
				continue
			}
			if body == "Shutting down..." {
				if len(crashLines) > 0 {
					crashLines = append(crashLines, s)
				}
				inPanic = false
				continue
			}
			spamCount++
			continue
		}
		if strings.HasPrefix(s, "BUG: KASAN:") || strings.HasPrefix(s, "KASAN: ") ||
			strings.HasPrefix(s, "SYZFAIL:") || strings.HasPrefix(s, "Kernel #PF @") ||
			strings.HasPrefix(s, "#GP @") || strings.HasPrefix(s, "Unhandled exception") {
			crashLines = append(crashLines, s)
			continue
		}
		if strings.HasPrefix(s, "TrapFrame {") {
			crashLines = append(crashLines, line)
			inTrapframe = true
			continue
		}
		if inPanic || ruxCrashMiscRe.MatchString(s) {
			crashLines = append(crashLines, line)
			continue
		}
		if strings.Contains(s, "Page Fault: Access violation") {
			spamCount++
		}
	}
	return entries, crashLines, spamCount, nil
}

func (t *Platform) runExtract(cmd *cobra.Command, rt *platform.Runtime, o *ExtractOpts, args []string) error {
	fs := cmd.Flags()
	if o.Count < 0 {
		return proc.UsageError("-count must be >= 0")
	}

	paths := t.DefaultPaths(rt.Workspace)
	targetStr := o.File
	if len(args) == 1 {
		if targetStr != "" {
			return proc.UsageError("cannot specify both -file/-log and a positional target")
		}
		targetStr = args[0]
	}
	if targetStr == "" {
		cand := filepath.Join(paths.ReproDir, "kernel.log")
		if isRegularFile(cand) {
			targetStr = cand
		} else {
			targetStr = paths.ReproDir
		}
	}

	logsToRead, crashDir, allDirLogs, err := resolveRuxLogs(targetStr, o.ScanAll)
	if err != nil {
		return proc.UsageError("%v", err)
	}
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] extract ruxos logs: %s\n", strings.Join(logsToRead, ", "))
		return nil
	}

	var entries []ruxProgEntry
	var primaryCrash []string
	var primaryLog string
	totalSpam := 0
	for idx, lp := range logsToRead {
		ents, clines, spam, err := parseRuxLogFile(lp)
		if err != nil {
			return err
		}
		for _, e := range ents {
			e.Index = len(entries)
			entries = append(entries, e)
		}
		totalSpam += spam
		if idx == 0 {
			primaryLog = filepath.Base(lp)
			primaryCrash = clines
		}
	}

	hasProgID := fs.Changed("id")
	hasProcID := fs.Changed("proc")
	if hasProgID && isDir(targetStr) && !o.ScanAll {
		found := false
		for _, e := range entries {
			if e.HasID && e.ProgID == o.ProgID {
				found = true
				break
			}
		}
		if !found {
			for _, extra := range allDirLogs {
				if extra == logsToRead[0] {
					continue
				}
				ents, _, spam, err := parseRuxLogFile(extra)
				if err != nil {
					continue
				}
				for _, e := range ents {
					if e.HasID && e.ProgID == o.ProgID {
						found = true
						break
					}
				}
				if found {
					totalSpam += spam
					for _, e := range ents {
						e.Index = len(entries)
						entries = append(entries, e)
					}
					break
				}
			}
		}
	}

	writingStdout := o.Output == "-" || (o.Output == "" && (o.Last || hasProgID || hasProcID))
	summaryOut := rt.Stdout
	if o.Output == "-" {
		summaryOut = rt.Stderr
	}

	if !o.Quiet && o.Output != "-" {
		if crashDir != "" {
			if desc, err := os.ReadFile(filepath.Join(crashDir, "description")); err == nil {
				if s := strings.TrimSpace(string(desc)); s != "" {
					fmt.Fprintf(summaryOut, "Description: %s\n", s)
				}
			}
		}
		if isDir(targetStr) && len(allDirLogs) > 1 && !o.ScanAll {
			fmt.Fprintf(summaryOut, "Source: %s (%d log* files in directory; pass -scan-all to scan all)\n",
				logsToRead[0], len(allDirLogs))
		} else {
			fmt.Fprintf(summaryOut, "Source: %s\n", strings.Join(logsToRead, ", "))
		}
		fmt.Fprintf(summaryOut, "Executed programs parsed: %d (suppressed guest log spam lines: %d)\n", len(entries), totalSpam)

		if len(primaryCrash) == 0 && crashDir != "" {
			repName := "report0"
			if m := ruxLogNumRe.FindStringSubmatch(primaryLog); len(m) == 2 {
				repName = "report" + m[1]
			}
			if rawRep, err := os.ReadFile(filepath.Join(crashDir, repName)); err == nil {
				for _, ln := range strings.Split(DeinterleaveKASAN(StripANSI(string(rawRep))), "\n") {
					if strings.TrimSpace(ln) != "" && !strings.Contains(ln, "tail report") {
						primaryCrash = append(primaryCrash, ln)
					}
				}
			}
		}

		fmt.Fprintf(summaryOut, "\n=== Crash Report Summary ===\n")
		if len(primaryCrash) > 0 {
			limit := len(primaryCrash)
			if limit > 30 {
				limit = 30
			}
			for _, ln := range primaryCrash[:limit] {
				fmt.Fprintln(summaryOut, ln)
			}
		} else {
			fmt.Fprintln(summaryOut, "(no panic / KASAN / SYZFAIL block found in log)")
		}

		if o.Count > 0 && !(writingStdout && o.Output == "") {
			start := len(entries) - o.Count
			if start < 0 {
				start = 0
			}
			shown := entries[start:]
			fmt.Fprintf(summaryOut, "\n=== Last %d Executing Programs ===\n", len(shown))
			for _, ent := range shown {
				ago := "n/a"
				if ent.Ago != "" {
					ago = ent.Ago + " ago"
				}
				idDisp := "id=?"
				if ent.HasID {
					idDisp = fmt.Sprintf("id=%d", ent.ProgID)
				}
				preview := strings.Join(ent.Calls, ", ")
				if len(ent.Calls) > 8 {
					preview = fmt.Sprintf("%s, ... (+%d more)", strings.Join(ent.Calls[:8], ", "), len(ent.Calls)-8)
				}
				fmt.Fprintf(summaryOut, "[%s] %-18s proc=%-4d %-9s calls=%-2d : %s\n",
					ent.LogName, ago, ent.Proc, idDisp, len(ent.Calls), preview)
			}
		}
	}

	wantExtract := o.Output != "" || o.Last || hasProgID || hasProcID
	if wantExtract {
		cands := entries
		if hasProgID {
			var filtered []ruxProgEntry
			for _, e := range cands {
				if e.HasID && e.ProgID == o.ProgID {
					filtered = append(filtered, e)
				}
			}
			if len(filtered) == 0 {
				return fmt.Errorf("no program with id=%d found", o.ProgID)
			}
			cands = filtered
		}
		if hasProcID {
			var filtered []ruxProgEntry
			for _, e := range cands {
				if e.Proc == o.ProcID {
					filtered = append(filtered, e)
				}
			}
			if len(filtered) == 0 {
				return fmt.Errorf("no program on proc=%d found", o.ProcID)
			}
			cands = filtered
		}
		if len(cands) == 0 {
			return fmt.Errorf("no 'executing program' entries found in log")
		}
		chosen := cands[len(cands)-1]
		formatted := formatRuxProg(chosen, o.WithHeader)
		if o.Output == "" || o.Output == "-" {
			if o.Output == "" && !o.Quiet {
				fmt.Fprintln(rt.Stdout, "\n=== Selected Program ===")
			}
			if _, err := rt.Stdout.Write([]byte(formatted)); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(o.Output), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(o.Output, []byte(formatted), 0o644); err != nil {
				return err
			}
			if !o.Quiet {
				fmt.Fprintf(rt.Stderr, "\nwrote program (proc=%d) to %s\n", chosen.Proc, o.Output)
			}
		}
	}

	if o.OutDir != "" {
		if len(entries) == 0 {
			return fmt.Errorf("no 'executing program' entries found to dump")
		}
		if err := os.MkdirAll(o.OutDir, 0o755); err != nil {
			return err
		}
		tail := o.Count
		if tail < 8 {
			tail = 8
		}
		cutoff := len(entries) - tail
		if cutoff < 0 {
			cutoff = 0
		}
		latest := map[int]ruxProgEntry{}
		for i, e := range entries {
			if o.AllProcs || e.Proc < 32 || (e.HasAgo && e.AgoSeconds <= 15.0) || i >= cutoff {
				latest[e.Proc] = e
			}
		}
		procs := make([]int, 0, len(latest))
		for p := range latest {
			procs = append(procs, p)
		}
		sort.Ints(procs)
		for _, p := range procs {
			ent := latest[p]
			suffix := ""
			if ent.HasID {
				suffix = fmt.Sprintf("-id%d", ent.ProgID)
			}
			dst := filepath.Join(o.OutDir, fmt.Sprintf("proc%d%s.prog", ent.Proc, suffix))
			if err := os.WriteFile(dst, []byte(formatRuxProg(ent, o.WithHeader)), 0o644); err != nil {
				return err
			}
		}
		if !o.Quiet {
			fmt.Fprintf(rt.Stderr, "dumped %d active per-proc program(s) into %s\n", len(procs), o.OutDir)
		}
	}
	return nil
}

func formatRuxProg(e ruxProgEntry, withHeader bool) string {
	var hdr []string
	if withHeader {
		hdr = append(hdr, "# {Threaded:false Repeat:true RepeatTimes:0 Procs:1 Sandbox:none CloseFDs:true UseTmpDir:true HandleSegv:true}")
	}
	bits := []string{"log=" + e.LogName, fmt.Sprintf("proc=%d", e.Proc)}
	if e.HasID {
		bits = append(bits, fmt.Sprintf("id=%d", e.ProgID))
	}
	if e.Ago != "" {
		bits = append(bits, "ago="+e.Ago)
	}
	hdr = append(hdr, "# source: "+strings.Join(bits, " "))
	return strings.Join(hdr, "\n") + "\n" + e.Text()
}

func parseAgoDuration(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	scale := map[string]float64{"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "ms": 1e-3, "s": 1, "m": 60, "h": 3600}
	matches := ruxDurTokRe.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, false
	}
	total := 0.0
	for _, m := range matches {
		v, err := strconv.ParseFloat(m[1], 64)
		if err == nil {
			total += v * scale[m[2]]
		}
	}
	return total, true
}

func resolveRuxLogs(targetPath string, scanAll bool) (selected []string, crashDir string, allLogN []string, err error) {
	st, serr := os.Stat(targetPath)
	if serr != nil {
		return nil, "", nil, fmt.Errorf("target path %q does not exist", targetPath)
	}
	if !st.IsDir() {
		return []string{targetPath}, filepath.Dir(targetPath), nil, nil
	}
	des, err := os.ReadDir(targetPath)
	if err != nil {
		return nil, "", nil, err
	}
	var cands []string
	for _, de := range des {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if ruxLogNumRe.MatchString(name) {
			p := filepath.Join(targetPath, name)
			cands = append(cands, p)
			allLogN = append(allLogN, p)
		} else if name == "repro.log" {
			cands = append(cands, filepath.Join(targetPath, name))
		}
	}
	sortRuxLogPaths(cands)
	sortRuxLogPaths(allLogN)
	if len(cands) == 0 && isRegularFile(filepath.Join(targetPath, "kernel.log")) {
		cands = []string{filepath.Join(targetPath, "kernel.log")}
	}
	if len(cands) == 0 {
		return nil, "", nil, fmt.Errorf("no log0..logN, repro.log, or kernel.log found in %s", targetPath)
	}
	if scanAll {
		return cands, targetPath, allLogN, nil
	}
	return []string{cands[0]}, targetPath, allLogN, nil
}

func sortRuxLogPaths(paths []string) {
	sort.Slice(paths, func(i, j int) bool {
		ni, nj := filepath.Base(paths[i]), filepath.Base(paths[j])
		mi, mj := ruxLogNumRe.FindStringSubmatch(ni), ruxLogNumRe.FindStringSubmatch(nj)
		if len(mi) == 2 && len(mj) == 2 {
			ai, _ := strconv.Atoi(mi[1])
			aj, _ := strconv.Atoi(mj[1])
			return ai < aj
		}
		if len(mi) == 2 {
			return true
		}
		if len(mj) == 2 {
			return false
		}
		return ni < nj
	})
}
