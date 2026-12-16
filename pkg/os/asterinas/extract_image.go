package asterinas

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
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

const (
	zlibHeaderWidth = 2
	sectorSize      = 512
)

var (
	syzImgCallRe  = regexp.MustCompile(`\b(syz_mount_image(?:\$([A-Za-z0-9_]+))?|syz_read_part_table)\s*\(([^\n]+)\)`)
	syzImgBlobRe  = regexp.MustCompile(`"\$([A-Za-z0-9+/=_-]+)"`)
	syzImgSizeRe  = regexp.MustCompile(`(0x[0-9a-fA-F]+|\d+)\s*,\s*&\([^)]*\)\s*=\s*$`)
	cMemcpyRe     = regexp.MustCompile(`(?s)memcpy\s*\(\s*\(void\s*\*\)\s*(0x[0-9a-fA-F]+|\d+)[uUlL]*\s*,\s*((?:"(?:\\.|[^"\\])*"\s*)+)\s*,\s*(0x[0-9a-fA-F]+|\d+)[uUlL]*\s*\)\s*;`)
	cStrLitRe     = regexp.MustCompile(`"((?:\\.|[^"\\])*)"`)
	cMountRe      = regexp.MustCompile(`(?s)\bsyz_mount_image\s*\(([^;]+?)\)\s*;`)
	cPartRe       = regexp.MustCompile(`(?s)\bsyz_read_part_table\s*\(([^;]+?)\)\s*;`)
	cCommentRe    = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cIntLitRe     = regexp.MustCompile(`(0x[0-9a-fA-F]+|\d+)`)
	sanitizeImgRe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
)

// EmbeddedImage represents one compressed filesystem or partition-table image
// extracted from a syzkaller C reproducer or .syz program.
type EmbeddedImage struct {
	Call         string
	FSType       string
	DeclaredSize int
	HasDeclared  bool
	Compressed   []byte
	Raw          []byte
}

// ExtractImageOpts holds all flags for `kia extract-image asterinas`.
type ExtractImageOpts struct {
	Input  string
	Output string
	Format string
	Index  int
	All    bool
	List   bool
	Pad512 bool
}

func (t *Platform) newExtractImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &ExtractImageOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags] [INPUT]",
		Short: "Extract embedded syz_mount_image / syz_read_part_table disk images from C or .syz reproducers",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runExtractImage(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"file": "input",
	}))
	fs.StringVar(&o.Input, "input", "", "path to repro.c or repro.syz (alias: -file)")
	fs.StringVar(&o.Output, "output", "", "output image file path or output directory (with -all)")
	fs.StringVar(&o.Format, "format", "auto", "input parser format: auto, c, or syz")
	fs.IntVar(&o.Index, "index", -1, "zero-based index of the image to extract when multiple exist")
	fs.BoolVar(&o.All, "all", false, "extract all embedded images into output directory")
	fs.BoolVar(&o.List, "list", false, "list embedded images without writing any files")
	fs.BoolVar(&o.Pad512, "pad-512", false, "zero-pad output image up to a 512-byte sector boundary")
	return cmd
}

// UnescapeCString decodes the body of a C string literal into raw bytes.
func UnescapeCString(literal string) ([]byte, error) {
	out := make([]byte, 0, len(literal))
	for i := 0; i < len(literal); {
		ch := literal[i]
		if ch != '\\' {
			out = append(out, ch)
			i++
			continue
		}
		i++
		if i >= len(literal) {
			break
		}
		esc := literal[i]
		switch esc {
		case 'a':
			out = append(out, 0x07)
			i++
		case 'b':
			out = append(out, 0x08)
			i++
		case 'f':
			out = append(out, 0x0C)
			i++
		case 'n':
			out = append(out, 0x0A)
			i++
		case 'r':
			out = append(out, 0x0D)
			i++
		case 't':
			out = append(out, 0x09)
			i++
		case 'v':
			out = append(out, 0x0B)
			i++
		case '\\':
			out = append(out, '\\')
			i++
		case '\'':
			out = append(out, '\'')
			i++
		case '"':
			out = append(out, '"')
			i++
		case '?':
			out = append(out, '?')
			i++
		case 'x':
			i++
			start := i
			for i < len(literal) && isHexDigit(literal[i]) {
				i++
			}
			if i == start {
				return nil, fmt.Errorf("invalid hex escape near offset %d", start)
			}
			v, err := strconv.ParseUint(literal[start:i], 16, 64)
			if err != nil {
				return nil, err
			}
			out = append(out, byte(v&0xFF))
		case '0', '1', '2', '3', '4', '5', '6', '7':
			start := i
			end := i + 3
			if end > len(literal) {
				end = len(literal)
			}
			for i < end && literal[i] >= '0' && literal[i] <= '7' {
				i++
			}
			v, err := strconv.ParseUint(literal[start:i], 8, 64)
			if err != nil {
				return nil, err
			}
			out = append(out, byte(v&0xFF))
		default:
			out = append(out, esc)
			i++
		}
	}
	return out, nil
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// InflateSyzImage decompresses a syzkaller zlib image matching puff_zlib_to_file()
// semantics: skip the 2-byte zlib header and inflate raw DEFLATE first so truncated
// or mutated adler32 trailers do not fail extraction, then fall back to standard zlib.
func InflateSyzImage(compressed []byte, declaredSize int, hasDeclared bool) ([]byte, error) {
	var cands [][]byte
	if hasDeclared && declaredSize > zlibHeaderWidth && declaredSize <= len(compressed) {
		cands = append(cands, compressed[:declaredSize])
	}
	if len(cands) == 0 || len(cands[0]) != len(compressed) {
		cands = append(cands, compressed)
	}

	var lastErr error
	for _, buf := range cands {
		if len(buf) < zlibHeaderWidth {
			continue
		}
		fr := flate.NewReader(bytes.NewReader(buf[zlibHeaderWidth:]))
		data, err := io.ReadAll(fr)
		_ = fr.Close()
		if len(data) > 0 && (err == nil || err == io.ErrUnexpectedEOF) {
			return data, nil
		}
		if err != nil {
			lastErr = err
		}

		zr, zerr := zlib.NewReader(bytes.NewReader(buf))
		if zerr == nil {
			zdata, rerr := io.ReadAll(zr)
			_ = zr.Close()
			if len(zdata) > 0 && rerr == nil {
				return zdata, nil
			}
			if rerr != nil {
				lastErr = rerr
			}
		} else {
			lastErr = zerr
		}
	}
	return nil, fmt.Errorf("failed to decompress embedded zlib image: %v", lastErr)
}

// ExtractImagesFromSyz extracts embedded disk images from a .syz program or log.
func ExtractImagesFromSyz(text string) ([]EmbeddedImage, error) {
	var results []EmbeddedImage
	seen := map[string]bool{}

	for _, loc := range syzImgCallRe.FindAllStringSubmatchIndex(text, -1) {
		callFull := text[loc[2]:loc[3]]
		fsType := ""
		if loc[4] >= 0 && loc[5] >= 0 {
			fsType = text[loc[4]:loc[5]]
		}
		if fsType == "" {
			if callFull == "syz_read_part_table" {
				fsType = "parttable"
			} else {
				fsType = "unknown"
			}
		}
		argsStr := text[loc[6]:loc[7]]
		blobLoc := syzImgBlobRe.FindStringSubmatchIndex(argsStr)
		if blobLoc == nil {
			continue
		}
		b64Str := argsStr[blobLoc[2]:blobLoc[3]]
		prefix := argsStr[:blobLoc[0]]

		declaredSize := 0
		hasDeclared := false
		if sm := syzImgSizeRe.FindAllStringSubmatch(prefix, -1); len(sm) > 0 {
			if v, err := strconv.ParseInt(sm[len(sm)-1][1], 0, 64); err == nil {
				declaredSize = int(v)
				hasDeclared = true
			}
		}

		compressed, err := decodeBase64Flexible(b64Str)
		if err != nil {
			return nil, fmt.Errorf("decode base64 blob in %s: %w", callFull, err)
		}
		key := fmt.Sprintf("%s|%s|%v|%d|%x", callFull, fsType, hasDeclared, declaredSize, sha256.Sum256(compressed))
		if seen[key] {
			continue
		}
		seen[key] = true

		raw, err := InflateSyzImage(compressed, declaredSize, hasDeclared)
		if err != nil {
			return nil, err
		}
		results = append(results, EmbeddedImage{
			Call:         callFull,
			FSType:       fsType,
			DeclaredSize: declaredSize,
			HasDeclared:  hasDeclared,
			Compressed:   compressed,
			Raw:          raw,
		})
	}
	return results, nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(s, "-", "+"), "_", "/")
	if rem := len(cleaned) % 4; rem != 0 {
		cleaned += strings.Repeat("=", 4-rem)
	}
	return base64.StdEncoding.DecodeString(cleaned)
}

func parseCInt(expr string) (uint64, bool) {
	cleaned := cCommentRe.ReplaceAllString(expr, " ")
	m := cIntLitRe.FindString(cleaned)
	if m == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(m, 0, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// ExtractImagesFromC extracts embedded disk images from a syzkaller C reproducer.
func ExtractImagesFromC(text string) ([]EmbeddedImage, error) {
	type cEvent struct {
		pos  int
		kind string
		subs []string
	}
	var events []cEvent
	for _, idx := range cMemcpyRe.FindAllStringSubmatchIndex(text, -1) {
		events = append(events, cEvent{
			pos:  idx[0],
			kind: "memcpy",
			subs: []string{text[idx[2]:idx[3]], text[idx[4]:idx[5]], text[idx[6]:idx[7]]},
		})
	}
	for _, idx := range cMountRe.FindAllStringSubmatchIndex(text, -1) {
		events = append(events, cEvent{
			pos:  idx[0],
			kind: "mount",
			subs: []string{text[idx[2]:idx[3]]},
		})
	}
	for _, idx := range cPartRe.FindAllStringSubmatchIndex(text, -1) {
		events = append(events, cEvent{
			pos:  idx[0],
			kind: "part",
			subs: []string{text[idx[2]:idx[3]]},
		})
	}
	sort.Slice(events, func(i, j int) bool { return events[i].pos < events[j].pos })

	buffers := map[uint64][]byte{}
	seen := map[string]bool{}
	var results []EmbeddedImage

	for _, ev := range events {
		switch ev.kind {
		case "memcpy":
			addr, err := strconv.ParseUint(ev.subs[0], 0, 64)
			if err != nil {
				continue
			}
			var data []byte
			for _, sm := range cStrLitRe.FindAllStringSubmatch(ev.subs[1], -1) {
				chunk, uerr := UnescapeCString(sm[1])
				if uerr != nil {
					return nil, uerr
				}
				data = append(data, chunk...)
			}
			declLen, err := strconv.ParseUint(ev.subs[2], 0, 64)
			if err == nil {
				if uint64(len(data)) < declLen {
					data = append(data, make([]byte, declLen-uint64(len(data)))...)
				} else if uint64(len(data)) > declLen {
					data = data[:declLen]
				}
			}
			buffers[addr] = data

		case "mount":
			args := strings.Split(ev.subs[0], ",")
			if len(args) < 7 {
				continue
			}
			fsAddr, hasFS := parseCInt(args[0])
			declSizeU, hasDecl := parseCInt(args[5])
			imgAddr, hasImg := parseCInt(args[6])
			if !hasImg {
				continue
			}
			compressed, ok := buffers[imgAddr]
			if !ok {
				continue
			}
			fsType := "unknown"
			if hasFS {
				if rawFS, ok := buffers[fsAddr]; ok {
					if idx := bytes.IndexByte(rawFS, 0); idx >= 0 {
						rawFS = rawFS[:idx]
					}
					if s := strings.TrimSpace(string(rawFS)); s != "" {
						fsType = s
					}
				}
			}
			key := fmt.Sprintf("syz_mount_image|%s|%v|%d|%x", fsType, hasDecl, declSizeU, sha256.Sum256(compressed))
			if seen[key] {
				continue
			}
			seen[key] = true
			raw, err := InflateSyzImage(compressed, int(declSizeU), hasDecl)
			if err != nil {
				return nil, err
			}
			callName := "syz_mount_image"
			if fsType != "unknown" {
				callName = "syz_mount_image$" + fsType
			}
			results = append(results, EmbeddedImage{
				Call:         callName,
				FSType:       fsType,
				DeclaredSize: int(declSizeU),
				HasDeclared:  hasDecl,
				Compressed:   compressed,
				Raw:          raw,
			})

		case "part":
			args := strings.Split(ev.subs[0], ",")
			if len(args) < 2 {
				continue
			}
			declSizeU, hasDecl := parseCInt(args[0])
			imgAddr, hasImg := parseCInt(args[1])
			if !hasImg {
				continue
			}
			compressed, ok := buffers[imgAddr]
			if !ok {
				continue
			}
			key := fmt.Sprintf("syz_read_part_table|parttable|%v|%d|%x", hasDecl, declSizeU, sha256.Sum256(compressed))
			if seen[key] {
				continue
			}
			seen[key] = true
			raw, err := InflateSyzImage(compressed, int(declSizeU), hasDecl)
			if err != nil {
				return nil, err
			}
			results = append(results, EmbeddedImage{
				Call:         "syz_read_part_table",
				FSType:       "parttable",
				DeclaredSize: int(declSizeU),
				HasDeclared:  hasDecl,
				Compressed:   compressed,
				Raw:          raw,
			})
		}
	}
	return results, nil
}

// ExtractImages extracts embedded images from inputPath according to fmtName ("auto", "c", or "syz").
func ExtractImages(inputPath, fmtName string) ([]EmbeddedImage, error) {
	rawBytes, err := os.ReadFile(inputPath)
	if err != nil {
		return nil, err
	}
	text := string(rawBytes)
	switch fmtName {
	case "syz":
		return ExtractImagesFromSyz(text)
	case "c":
		return ExtractImagesFromC(text)
	case "auto", "":
		if strings.EqualFold(filepath.Ext(inputPath), ".c") {
			imgs, err := ExtractImagesFromC(text)
			if err != nil || len(imgs) > 0 {
				return imgs, err
			}
			return ExtractImagesFromSyz(text)
		}
		imgs, err := ExtractImagesFromSyz(text)
		if err != nil || len(imgs) > 0 {
			return imgs, err
		}
		return ExtractImagesFromC(text)
	default:
		return nil, proc.UsageError("invalid -format %q (expected auto, c, or syz)", fmtName)
	}
}

func (t *Platform) runExtractImage(cmd *cobra.Command, rt *platform.Runtime, o *ExtractImageOpts, args []string) error {
	fs := cmd.Flags()
	if len(args) == 1 && o.Input != "" {
		return proc.UsageError("specify input either positionally or via -input, not both")
	}
	if o.All && fs.Changed("index") {
		return proc.UsageError("-all and -index cannot be combined")
	}
	switch o.Format {
	case "auto", "c", "syz":
	default:
		return proc.UsageError("-format must be auto, c, or syz (got %q)", o.Format)
	}

	paths := t.DefaultPaths(rt.Workspace)
	inputPath := o.Input
	if len(args) == 1 {
		inputPath = args[0]
	}
	if inputPath == "" {
		candC := filepath.Join(paths.ReproDir, "repro.c")
		candSyz := filepath.Join(paths.ReproDir, "repro.syz")
		if isRegularFile(candC) {
			inputPath = candC
		} else if isRegularFile(candSyz) {
			inputPath = candSyz
		} else {
			inputPath = candC
		}
	}
	if !isRegularFile(inputPath) {
		return proc.UsageError("input file not found: %q", inputPath)
	}

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] extract-image asterinas input=%s format=%s output=%s\n", inputPath, o.Format, o.Output)
		return nil
	}

	images, err := ExtractImages(inputPath, o.Format)
	if err != nil {
		return err
	}
	if len(images) == 0 {
		return fmt.Errorf("no embedded syz_mount_image or syz_read_part_table images found in %s", inputPath)
	}

	if o.List {
		for idx, img := range images {
			sum := sha256.Sum256(img.Raw)
			fmt.Fprintf(rt.Stdout, "[%d] call=%s fs=%s compressed=%dB raw=%dB sha256=%s\n",
				idx, img.Call, img.FSType, len(img.Compressed), len(img.Raw), hex.EncodeToString(sum[:])[:12])
		}
		return nil
	}

	type sel struct {
		idx int
		img EmbeddedImage
	}
	var selected []sel
	if o.All {
		for idx, img := range images {
			selected = append(selected, sel{idx: idx, img: img})
		}
	} else if fs.Changed("index") {
		if o.Index < 0 || o.Index >= len(images) {
			return proc.UsageError("-index %d out of range (found %d image(s))", o.Index, len(images))
		}
		selected = []sel{{idx: o.Index, img: images[o.Index]}}
	} else if len(images) == 1 {
		selected = []sel{{idx: 0, img: images[0]}}
	} else {
		fmt.Fprintf(rt.Stderr, "error: found %d embedded images in %s; pass -index N or -all (use -list to inspect)\n", len(images), inputPath)
		for idx, img := range images {
			fmt.Fprintf(rt.Stderr, "  [%d] call=%s fs=%s raw=%dB\n", idx, img.Call, img.FSType, len(img.Raw))
		}
		return proc.UsageError("multiple embedded images found; specify -index or -all")
	}

	type writtenEntry struct {
		img  EmbeddedImage
		dest string
	}
	var written []writtenEntry
	for _, s := range selected {
		data := s.img.Raw
		if o.Pad512 && len(data)%sectorSize != 0 {
			pad := sectorSize - (len(data) % sectorSize)
			padded := make([]byte, len(data)+pad)
			copy(padded, data)
			data = padded
		}

		fsSlug := sanitizeImageName(s.img.FSType)
		var dest string
		if len(selected) == 1 && o.Output != "" && !isDir(o.Output) {
			dest = o.Output
		} else {
			outDir := o.Output
			if outDir == "" {
				outDir = paths.ReproDir
			}
			fname := fsSlug + ".img"
			if len(images) > 1 {
				fname = fmt.Sprintf("%s-%d.img", fsSlug, s.idx)
			}
			dest = filepath.Join(outDir, fname)
		}

		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(rt.Stdout, "[extract-image] wrote %s (call=%s, fs=%s, size=%d bytes, sha256=%s)\n",
			dest, s.img.Call, s.img.FSType, len(data), hex.EncodeToString(sum[:])[:16])
		absDest, _ := filepath.Abs(dest)
		written = append(written, writtenEntry{img: s.img, dest: absDest})
	}

	if len(written) == 1 {
		img := written[0].img
		dest := written[0].dest
		if rel, err := filepath.Rel(rt.Workspace.Root, dest); err == nil && !strings.HasPrefix(rel, "..") {
			dest = rel
		}
		switch img.FSType {
		case "ext2":
			fmt.Fprintf(rt.Stdout, "[extract-image] QEMU:  kia qemu asterinas -scratch-ext2 %s\n", dest)
			fmt.Fprintf(rt.Stdout, "[extract-image] Guest: mkdir -p /tmp/mnt && mount -t ext2 /dev/vdb /tmp/mnt\n")
		case "parttable":
			fmt.Fprintf(rt.Stdout, "[extract-image] QEMU:  kia qemu asterinas -scratch-ext2 %s\n", dest)
		default:
			fsArg := img.FSType
			if fsArg == "unknown" {
				fsArg = "exfat"
			}
			fmt.Fprintf(rt.Stdout, "[extract-image] QEMU:  kia qemu asterinas -scratch-exfat %s\n", dest)
			fmt.Fprintf(rt.Stdout, "[extract-image] Guest: mkdir -p /tmp/mnt && mount -t %s /dev/nvme0n1 /tmp/mnt\n", fsArg)
		}
	}
	return nil
}

func sanitizeImageName(name string) string {
	cleaned := strings.Trim(sanitizeImgRe.ReplaceAllString(name, "_"), "_")
	if cleaned == "" {
		return "image"
	}
	return cleaned
}
