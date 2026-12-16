package syz

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/proc"
)

// ExtractProfile customizes crash-line detection for a target OS.
type ExtractProfile struct {
	CrashStartRe    *regexp.Regexp
	IgnoreRe        *regexp.Regexp
	MaxExcerptLines int
	DefaultHeader   string
}

// ExtractOpts controls syzkaller program extraction from repro or crash logs.
type ExtractOpts struct {
	Input      string
	Output     string // "-" writes to stdout
	OutDir     string
	Mode       string // auto, repro, crash
	Last       int
	Proc       int // -1 means unfiltered
	ID         string
	Index      int // negative counts from end; -1 is last
	ExactTitle bool
	WithHeader bool
	Quiet      bool
	Stdout     io.Writer
	Stderr     io.Writer
}

type reproAttempt struct {
	step           int
	optsRaw        string
	calls          []string
	crashed        bool
	crashTitle     string
	beforeExtractC bool
}

type crashProgram struct {
	source string
	proc   int
	id     string
	calls  []string
}

var (
	reproTargetRe    = regexp.MustCompile(`reproducing crash '([^']+)'`)
	testingProgRe    = regexp.MustCompile(`testing program \(duration=[^,]+,\s*(\{.*\})\)`)
	execProgHeaderRe = regexp.MustCompile(`executing program\s+(\d+)(?:\s*\(id=(\d+)\))?:`)
	progCrashedRe    = regexp.MustCompile(`program crashed:\s*(.+)$`)
	logNumFileRe     = regexp.MustCompile(`^log(\d+)$`)
	syzCallLineRe    = regexp.MustCompile(`^(?:r\d+\s*=\s*)?[a-zA-Z0-9_]+(?:\$[a-zA-Z0-9_]+)?\(`)
)

// Extract parses either a syz-repro log or raw crash logs (log0..logN) and
// writes the selected program(s) plus an optional summary on stderr.
func Extract(opts ExtractOpts, profile ExtractProfile) error {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.Last <= 0 {
		opts.Last = 5
	}
	if opts.Output == "" {
		opts.Output = "-"
	}
	if profile.MaxExcerptLines <= 0 {
		profile.MaxExcerptLines = 20
	}
	if profile.DefaultHeader == "" {
		profile.DefaultHeader = "# {Threaded:false Repeat:true RepeatTimes:0 Procs:1 Sandbox:none CloseFDs:true UseTmpDir:true HandleSegv:true}"
	}

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "repro" && mode != "crash" {
		return proc.UsageError("invalid -mode %q (expected auto, repro, or crash)", opts.Mode)
	}

	targetPath, detectedMode, err := resolveExtractTarget(opts.Input, mode)
	if err != nil {
		return err
	}
	if detectedMode == "repro" {
		return extractFromReproLog(targetPath, opts)
	}
	return extractFromCrashLogs(targetPath, opts, profile)
}

func resolveExtractTarget(input, mode string) (string, string, error) {
	st, err := os.Stat(input)
	if err != nil {
		return "", "", proc.UsageError("input path %q does not exist: %v", input, err)
	}

	if st.IsDir() {
		reproLog := filepath.Join(input, "repro.log")
		if mode == "repro" {
			if _, err := os.Stat(reproLog); err == nil {
				return reproLog, "repro", nil
			}
			return "", "", proc.UsageError("repro.log not found under %q", input)
		}
		if mode == "auto" {
			if _, err := os.Stat(reproLog); err == nil {
				return reproLog, "repro", nil
			}
		}
		return input, "crash", nil
	}

	if mode != "auto" {
		return input, mode, nil
	}
	raw, err := os.ReadFile(input)
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(string(CleanLog(raw)), "\n")
	limit := len(lines)
	if limit > 80 {
		limit = 80
	}
	for _, ln := range lines[:limit] {
		if strings.Contains(ln, "reproducing crash '") || strings.Contains(ln, "testing program (duration=") {
			return input, "repro", nil
		}
	}
	return input, "crash", nil
}

func extractFromReproLog(path string, opts ExtractOpts) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(CleanLog(raw)), "\n")

	targetTitle := ""
	var attempts []*reproAttempt
	var cur *reproAttempt
	inProg := false
	seenExtractC := false

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if m := reproTargetRe.FindStringSubmatch(line); m != nil && targetTitle == "" {
			targetTitle = m[1]
		}
		if strings.Contains(line, "extracting C reproducer") {
			seenExtractC = true
			for i := len(attempts) - 1; i >= 0; i-- {
				if attempts[i].crashed {
					attempts[i].beforeExtractC = true
					break
				}
			}
		}
		if m := testingProgRe.FindStringSubmatch(line); m != nil {
			cur = &reproAttempt{
				step:    len(attempts) + 1,
				optsRaw: m[1],
			}
			attempts = append(attempts, cur)
			inProg = false
			continue
		}
		if cur == nil {
			continue
		}
		if strings.Contains(line, "executing program") {
			inProg = true
			cur.calls = nil
			continue
		}
		if m := progCrashedRe.FindStringSubmatch(line); m != nil {
			cur.crashed = true
			cur.crashTitle = strings.TrimSpace(m[1])
			inProg = false
			continue
		}
		if strings.Contains(line, "program did not crash") {
			cur.crashed = false
			inProg = false
			continue
		}
		if inProg {
			if line == "" || strings.HasPrefix(line, "20") && strings.Contains(line, " ") {
				inProg = false
				continue
			}
			if syzCallLineRe.MatchString(line) {
				cur.calls = append(cur.calls, line)
			}
		}
	}

	var candidates []*reproAttempt
	for _, a := range attempts {
		if !a.crashed || len(a.calls) == 0 {
			continue
		}
		if opts.ExactTitle && targetTitle != "" && a.crashTitle != targetTitle {
			continue
		}
		candidates = append(candidates, a)
	}
	if len(candidates) == 0 {
		return fmt.Errorf("no crashing program found in repro log %q", path)
	}

	// Prefer shortest crashing attempt; break ties in favor of beforeExtractC,
	// then latest step.
	best := candidates[0]
	for _, c := range candidates[1:] {
		if len(c.calls) < len(best.calls) {
			best = c
			continue
		}
		if len(c.calls) == len(best.calls) {
			if c.beforeExtractC && !best.beforeExtractC {
				best = c
			} else if c.beforeExtractC == best.beforeExtractC && c.step > best.step {
				best = c
			}
		}
	}

	if !opts.Quiet {
		fmt.Fprintf(opts.Stderr, "[extract] mode=repro file=%s target=%q attempts=%d crashing=%d chosen_step=%d calls=%d seen_extract_c=%v\n",
			path, targetTitle, len(attempts), len(candidates), best.step, len(best.calls), seenExtractC)
	}

	var b strings.Builder
	if best.optsRaw != "" {
		fmt.Fprintf(&b, "# %s\n", best.optsRaw)
	}
	for _, call := range best.calls {
		b.WriteString(call)
		b.WriteByte('\n')
	}
	return writeExtractOutput(opts.Output, b.String(), opts.Stdout)
}

func extractFromCrashLogs(path string, opts ExtractOpts, profile ExtractProfile) error {
	files, err := collectCrashLogFiles(path)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return proc.UsageError("no crash log files found at %q", path)
	}

	var allProgs []crashProgram
	var excerpt []string
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		progs, lines := parseSingleCrashLog(filepath.Base(f), string(CleanLog(raw)), profile)
		allProgs = append(allProgs, progs...)
		if len(excerpt) == 0 && len(lines) > 0 {
			excerpt = lines
		}
	}

	var filtered []crashProgram
	for _, p := range allProgs {
		if opts.Proc >= 0 && p.proc != opts.Proc {
			continue
		}
		if opts.ID != "" && p.id != opts.ID {
			continue
		}
		if len(p.calls) == 0 {
			continue
		}
		filtered = append(filtered, p)
	}

	if !opts.Quiet {
		fmt.Fprintf(opts.Stderr, "[extract] mode=crash files=%d programs=%d matched=%d\n",
			len(files), len(allProgs), len(filtered))
		if len(excerpt) > 0 {
			fmt.Fprintln(opts.Stderr, "[extract] crash excerpt:")
			for _, ln := range excerpt {
				fmt.Fprintf(opts.Stderr, "  %s\n", ln)
			}
		}
		start := len(filtered) - opts.Last
		if start < 0 {
			start = 0
		}
		for i := start; i < len(filtered); i++ {
			p := filtered[i]
			fmt.Fprintf(opts.Stderr, "  [%d] source=%s proc=%d id=%s calls=%d\n",
				i, p.source, p.proc, p.id, len(p.calls))
		}
	}

	if len(filtered) == 0 {
		return fmt.Errorf("no matching syzkaller programs found in %q", path)
	}

	if opts.OutDir != "" {
		if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
			return fmt.Errorf("create -out-dir %q: %w", opts.OutDir, err)
		}
		latestByProc := make(map[int]crashProgram)
		for _, p := range filtered {
			latestByProc[p.proc] = p
		}
		procs := make([]int, 0, len(latestByProc))
		for pid := range latestByProc {
			procs = append(procs, pid)
		}
		sort.Ints(procs)
		for _, pid := range procs {
			p := latestByProc[pid]
			outPath := filepath.Join(opts.OutDir, fmt.Sprintf("proc%d.syz", pid))
			content := formatCrashProgram(p, opts.WithHeader, profile.DefaultHeader)
			if err := os.WriteFile(outPath, []byte(content), 0o644); err != nil {
				return err
			}
		}
		if !opts.Quiet {
			fmt.Fprintf(opts.Stderr, "[extract] wrote %d per-proc program(s) to %s\n", len(procs), opts.OutDir)
		}
		return nil
	}

	idx := opts.Index
	if idx < 0 {
		idx = len(filtered) + idx
	}
	if idx < 0 || idx >= len(filtered) {
		return proc.UsageError("-index %d out of range for %d matched program(s)", opts.Index, len(filtered))
	}
	selected := filtered[idx]
	content := formatCrashProgram(selected, opts.WithHeader, profile.DefaultHeader)
	return writeExtractOutput(opts.Output, content, opts.Stdout)
}

func formatCrashProgram(p crashProgram, withHeader bool, defaultHeader string) string {
	var b strings.Builder
	if withHeader {
		b.WriteString(defaultHeader)
		b.WriteByte('\n')
		fmt.Fprintf(&b, "# source: log=%s proc=%d", p.source, p.proc)
		if p.id != "" {
			fmt.Fprintf(&b, " id=%s", p.id)
		}
		b.WriteByte('\n')
	}
	for _, c := range p.calls {
		b.WriteString(c)
		b.WriteByte('\n')
	}
	return b.String()
}

func collectCrashLogFiles(path string) ([]string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return []string{path}, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	type numbered struct {
		num  int
		path string
	}
	var numberedLogs []numbered
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if m := logNumFileRe.FindStringSubmatch(e.Name()); m != nil {
			n, _ := strconv.Atoi(m[1])
			numberedLogs = append(numberedLogs, numbered{num: n, path: filepath.Join(path, e.Name())})
		}
	}
	if len(numberedLogs) > 0 {
		sort.Slice(numberedLogs, func(i, j int) bool { return numberedLogs[i].num < numberedLogs[j].num })
		res := make([]string, 0, len(numberedLogs))
		for _, item := range numberedLogs {
			res = append(res, item.path)
		}
		return res, nil
	}
	for _, name := range []string{"kernel.log", "repro.log"} {
		cand := filepath.Join(path, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return []string{cand}, nil
		}
	}
	return nil, nil
}

func parseSingleCrashLog(source, text string, profile ExtractProfile) ([]crashProgram, []string) {
	var progs []crashProgram
	var cur *crashProgram
	var excerpt []string
	capturingExcerpt := false

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if m := execProgHeaderRe.FindStringSubmatch(line); m != nil {
			if cur != nil {
				progs = append(progs, *cur)
			}
			pid, _ := strconv.Atoi(m[1])
			cur = &crashProgram{
				source: source,
				proc:   pid,
				id:     m[2],
			}
			continue
		}

		if cur != nil {
			if line == "" || (profile.CrashStartRe != nil && profile.CrashStartRe.MatchString(line)) {
				progs = append(progs, *cur)
				cur = nil
			} else if syzCallLineRe.MatchString(line) {
				cur.calls = append(cur.calls, line)
				continue
			} else {
				progs = append(progs, *cur)
				cur = nil
			}
		}

		if profile.CrashStartRe != nil {
			if profile.IgnoreRe != nil && profile.IgnoreRe.MatchString(line) {
				continue
			}
			if !capturingExcerpt && profile.CrashStartRe.MatchString(line) {
				capturingExcerpt = true
			}
			if capturingExcerpt && len(excerpt) < profile.MaxExcerptLines && line != "" {
				excerpt = append(excerpt, line)
			}
		}
	}
	if cur != nil {
		progs = append(progs, *cur)
	}
	return progs, excerpt
}

func writeExtractOutput(outPath, content string, stdout io.Writer) error {
	if outPath == "-" {
		_, err := io.WriteString(stdout, content)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, []byte(content), 0o644)
}
