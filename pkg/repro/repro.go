package repro

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/image"
)

// Mode selects how an input reproducer file is executed.
type Mode string

const (
	ModeAuto   Mode = "auto"
	ModeC      Mode = "c"
	ModeSyz    Mode = "syz"
	ModeBinary Mode = "binary"
)

// ParseMode normalizes a user-supplied --mode flag value.
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ModeAuto, nil
	case "c":
		return ModeC, nil
	case "syz", "prog":
		return ModeSyz, nil
	case "binary", "bin", "elf":
		return ModeBinary, nil
	default:
		return "", fmt.Errorf("invalid mode %q (expected auto, c, syz, or binary)", raw)
	}
}

// ResolveDefaultFile selects the default reproducer file under reproDir when
// the user did not pass an explicit path.
func ResolveDefaultFile(reproDir string, mode Mode, preferSyz bool) string {
	if mode == ModeSyz || (mode == ModeAuto && preferSyz) {
		syz := filepath.Join(reproDir, "repro.syz")
		prog := filepath.Join(reproDir, "repro.prog")
		if fileExists(syz) || !fileExists(prog) {
			return syz
		}
		return prog
	}
	if mode == ModeC || mode == ModeBinary {
		return filepath.Join(reproDir, "repro.c")
	}
	for _, name := range []string{"repro.c", "repro.syz", "repro.prog"} {
		cand := filepath.Join(reproDir, name)
		if fileExists(cand) {
			return cand
		}
	}
	return filepath.Join(reproDir, "repro.c")
}

// DetectMode resolves ModeAuto into ModeBinary, ModeC, or ModeSyz using ELF
// magic bytes, file extension, and lightweight content inspection.
func DetectMode(path string, requested Mode) (Mode, error) {
	if requested != "" && requested != ModeAuto {
		return requested, nil
	}
	isELF, err := image.IsELF(path)
	if err != nil {
		return "", err
	}
	if isELF {
		return ModeBinary, nil
	}

	switch strings.ToLower(filepath.Ext(path)) {
	case ".c":
		return ModeC, nil
	case ".syz", ".prog":
		return ModeSyz, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return detectContentMode(string(data)), nil
}

var (
	cMarkerRe   = regexp.MustCompile(`(?m)^\s*#\s*(include|define)\b|\bint\s+main\s*\(`)
	syzCallRe   = regexp.MustCompile(`(?m)^\s*(?:r\d+\s*=\s*)?[a-zA-Z0-9_]+(?:\$[a-zA-Z0-9_]+)?\(`)
	nestedBrace = regexp.MustCompile(`[A-Za-z0-9_]+:\{[^{}]*\}`)
	goFieldRe   = regexp.MustCompile(`([A-Za-z0-9_]+):("[^"]*"|[^\s,}]+)`)
)

func detectContentMode(text string) Mode {
	if cMarkerRe.MatchString(text) {
		return ModeC
	}
	if syzCallRe.MatchString(text) {
		return ModeSyz
	}
	return ModeC
}

// HeaderOpts holds syzkaller program options parsed from leading `# {...}`
// comment lines (supporting both JSON and Go struct-literal formats).
type HeaderOpts struct {
	Raw        string
	Procs      *int
	Repeat     *int // 0 = infinite repeat, 1 = once, N = N repeats
	Sandbox    *string
	Threaded   *bool
	HandleSegv *bool
	UseTmpDir  *bool
	CloseFDs   *bool
	Tun        *bool
	VHCI       *bool
}

// ParseHeaderFile parses the first `# {...}` header comment from path.
// If no header comment is present, returns an empty HeaderOpts with nil error.
func ParseHeaderFile(path string) (*HeaderOpts, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for len(lines) < 32 && sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return ParseHeader(strings.Join(lines, "\n")), nil
}

// ParseHeader extracts options from leading `# {...}` comment lines in text.
func ParseHeader(text string) *HeaderOpts {
	opts := &HeaderOpts{}
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			break
		}
		body := strings.TrimSpace(strings.TrimPrefix(line, "#"))
		if !strings.HasPrefix(body, "{") || !strings.HasSuffix(body, "}") {
			continue
		}
		opts.Raw = body
		if parseJSONHeader(body, opts) {
			return opts
		}
		parseGoStructHeader(body, opts)
		return opts
	}
	return opts
}

func parseJSONHeader(body string, out *HeaderOpts) bool {
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return false
	}
	norm := make(map[string]any, len(raw))
	for k, v := range raw {
		norm[strings.ToLower(k)] = v
	}

	if v, ok := asInt(norm["procs"]); ok {
		out.Procs = intPtr(v)
	}
	if v, ok := norm["repeat"]; ok {
		switch tv := v.(type) {
		case bool:
			if tv {
				out.Repeat = intPtr(0)
			} else {
				out.Repeat = intPtr(1)
			}
		case float64:
			out.Repeat = intPtr(int(tv))
		}
	}
	for _, k := range []string{"repeattimes", "repeat_times"} {
		if v, ok := asInt(norm[k]); ok && v > 0 {
			out.Repeat = intPtr(v)
		}
	}
	if s, ok := norm["sandbox"].(string); ok {
		out.Sandbox = strPtr(s)
	}
	if b, ok := norm["threaded"].(bool); ok {
		out.Threaded = boolPtr(b)
	}
	for _, k := range []string{"segv", "handlesegv", "handle_segv"} {
		if b, ok := norm[k].(bool); ok {
			out.HandleSegv = boolPtr(b)
		}
	}
	for _, k := range []string{"tmpdir", "usetmpdir", "use_tmp_dir"} {
		if b, ok := norm[k].(bool); ok {
			out.UseTmpDir = boolPtr(b)
		}
	}
	for _, k := range []string{"close_fds", "closefds"} {
		if b, ok := norm[k].(bool); ok {
			out.CloseFDs = boolPtr(b)
		}
	}
	for _, k := range []string{"tun", "net_injection", "netinjection"} {
		if b, ok := norm[k].(bool); ok {
			out.Tun = boolPtr(b)
		}
	}
	for _, k := range []string{"vhci", "vhci_injection", "vhciinjection"} {
		if b, ok := norm[k].(bool); ok {
			out.VHCI = boolPtr(b)
		}
	}
	return true
}

func parseGoStructHeader(body string, out *HeaderOpts) {
	inner := strings.TrimSpace(body[1 : len(body)-1])
	// Iteratively strip nested struct fields such as LegacyOptions:{...}.
	for {
		next := nestedBrace.ReplaceAllString(inner, "")
		if next == inner {
			break
		}
		inner = next
	}

	fields := make(map[string]string)
	for _, m := range goFieldRe.FindAllStringSubmatch(inner, -1) {
		key := strings.ToLower(m[1])
		val := strings.Trim(m[2], `"`)
		fields[key] = val
	}

	if s, ok := fields["procs"]; ok {
		if n, err := strconv.Atoi(s); err == nil {
			out.Procs = intPtr(n)
		}
	}
	if s, ok := fields["repeat"]; ok {
		switch strings.ToLower(s) {
		case "true":
			out.Repeat = intPtr(0)
		case "false":
			out.Repeat = intPtr(1)
		default:
			if n, err := strconv.Atoi(s); err == nil {
				out.Repeat = intPtr(n)
			}
		}
	}
	if s, ok := fields["repeattimes"]; ok {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			out.Repeat = intPtr(n)
		}
	}
	if s, ok := fields["sandbox"]; ok {
		out.Sandbox = strPtr(s)
	}
	if b, ok := parseBoolStr(fields["threaded"]); ok {
		out.Threaded = boolPtr(b)
	}
	if b, ok := parseBoolStr(fields["handlesegv"]); ok {
		out.HandleSegv = boolPtr(b)
	}
	if b, ok := parseBoolStr(fields["usetmpdir"]); ok {
		out.UseTmpDir = boolPtr(b)
	}
	if b, ok := parseBoolStr(fields["closefds"]); ok {
		out.CloseFDs = boolPtr(b)
	}
	if b, ok := parseBoolStr(fields["netinjection"]); ok {
		out.Tun = boolPtr(b)
	}
	if b, ok := parseBoolStr(fields["vhciinjection"]); ok {
		out.VHCI = boolPtr(b)
	}
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case string:
		i, err := strconv.Atoi(n)
		return i, err == nil
	default:
		return 0, false
	}
}

func parseBoolStr(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
