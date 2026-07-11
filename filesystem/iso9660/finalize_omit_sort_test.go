package iso9660_test

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
)

// These tests lock in the writer-side behaviour of the OmitVersionSuffix and
// SortDirectoryRecords FinalizeOptions by inspecting the raw ISO9660 directory
// records, rather than reading the image back through iso9660.Read (which
// normalises identifiers and hides on-disc ordering).

// rawRecord is a minimally-parsed ISO9660 directory record.
type rawRecord struct {
	location uint32
	dataLen  uint32
	isDir    bool
	ident    string
}

// dataStartSector is the sector at which the volume descriptors begin; the PVD
// is the first one.
const dataStartSector = 16

// rootDirRecord returns the location (LBA) and data length of the root
// directory, read from the primary volume descriptor at sector 16, offset 156.
func rootDirRecord(t *testing.T, data []byte) (location, dataLen uint32) {
	t.Helper()
	const rootRecordOffset = 156
	off := dataStartSector*testISOBlockSize + rootRecordOffset
	if off+18 > len(data) {
		t.Fatalf("image too small to contain a PVD root record (%d bytes)", len(data))
	}
	location = binary.LittleEndian.Uint32(data[off+2 : off+6])
	dataLen = binary.LittleEndian.Uint32(data[off+10 : off+14])
	return location, dataLen
}

// jolietRootDirRecord finds the Joliet supplementary volume descriptor (type
// 0x02) by scanning the volume-descriptor set from sector 16 up to the
// terminator (type 0xFF), and returns its root directory location and data
// length (record at descriptor offset 156).
func jolietRootDirRecord(t *testing.T, data []byte) (location, dataLen uint32) {
	t.Helper()
	const rootRecordOffset = 156
	for sector := dataStartSector; (sector+1)*testISOBlockSize <= len(data); sector++ {
		off := sector * testISOBlockSize
		switch data[off] {
		case 0xFF: // volume descriptor set terminator
			t.Fatalf("no supplementary (Joliet) volume descriptor found")
		case 0x02: // supplementary volume descriptor
			rec := off + rootRecordOffset
			location = binary.LittleEndian.Uint32(data[rec+2 : rec+6])
			dataLen = binary.LittleEndian.Uint32(data[rec+10 : rec+14])
			return location, dataLen
		}
	}
	t.Fatalf("volume descriptor set not terminated before end of image")
	return 0, 0
}

// ucs2BE encodes a string as big-endian UCS-2, matching the on-disc encoding of
// Joliet file identifiers (the package's own ucs2StringToBytes is unexported).
func ucs2BE(s string) string {
	b := make([]byte, 0, 2*len(s))
	for _, r := range s {
		b = append(b, byte(r>>8), byte(r&0xff))
	}
	return string(b)
}

// parseDirRecords parses the directory extent at the given LBA into its records,
// in on-disc order. It honours block boundaries: a zero length byte means the
// remaining bytes in the current logical block are padding and the next record
// starts at the following block.
func parseDirRecords(t *testing.T, data []byte, location, dataLen uint32) []rawRecord {
	t.Helper()
	var recs []rawRecord
	start := int(location) * testISOBlockSize
	end := start + int(dataLen)
	if end > len(data) {
		t.Fatalf("directory extent [%d,%d) exceeds image size %d", start, end, len(data))
	}
	pos := start
	for pos < end {
		recLen := int(data[pos])
		if recLen == 0 {
			// pad to the next logical block boundary
			pos = ((pos / testISOBlockSize) + 1) * testISOBlockSize
			continue
		}
		loc := binary.LittleEndian.Uint32(data[pos+2 : pos+6])
		dl := binary.LittleEndian.Uint32(data[pos+10 : pos+14])
		flags := data[pos+25]
		lenFi := int(data[pos+32])
		ident := string(data[pos+33 : pos+33+lenFi])
		recs = append(recs, rawRecord{
			location: loc,
			dataLen:  dl,
			isDir:    flags&0x02 != 0,
			ident:    ident,
		})
		pos += recLen
	}
	return recs
}

// childIdents returns the file identifiers of a directory's child records,
// excluding the "." (0x00) and ".." (0x01) self/parent records.
func childIdents(recs []rawRecord) []string {
	idents := make([]string, 0, len(recs))
	for _, r := range recs {
		if r.ident == "\x00" || r.ident == "\x01" {
			continue
		}
		idents = append(idents, r.ident)
	}
	return idents
}

// findChildDir returns the record for a named child directory.
func findChildDir(t *testing.T, recs []rawRecord, name string) rawRecord {
	t.Helper()
	for _, r := range recs {
		if r.isDir && r.ident == name {
			return r
		}
	}
	t.Fatalf("child directory %q not found in records %v", name, recs)
	return rawRecord{}
}

// omitSortWorkspace builds a directory tree whose on-disc (walk) ordering
// deliberately differs from ISO9660 §9.3 identifier ordering, so that the
// effect of SortDirectoryRecords is observable. It also includes an
// extensionless file to exercise the trailing-dot handling of OmitVersionSuffix.
//
// Root children, in identifier order: A.TXT, B.TXT, M, SUB/, ZETA.BIN
// SUB children, in identifier order:  ALPHA.DAT, BETA.DAT, GAMMA.DAT
func omitSortWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		// mixed case so walk order (raw bytes) != identifier order (upper-cased)
		"B.TXT":    []byte("b"),
		"a.txt":    []byte("a"),
		"m":        []byte("extensionless"),
		"Zeta.bin": []byte("z"),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}
	sub := filepath.Join(dir, "SUB")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("failed to mkdir SUB: %v", err)
	}
	subFiles := map[string][]byte{
		// walk order [Gamma, alpha, beta] (G<a<b by byte) differs from
		// identifier order [ALPHA, BETA, GAMMA]
		"Gamma.dat": []byte("g"),
		"alpha.dat": []byte("a"),
		"beta.dat":  []byte("b"),
	}
	for name, content := range subFiles {
		if err := os.WriteFile(filepath.Join(sub, name), content, 0o600); err != nil {
			t.Fatalf("failed to write SUB/%s: %v", name, err)
		}
	}
	return dir
}

// finalizeWorkspace builds a fresh workspace tree (Finalize consumes/deletes
// the workspace, so it cannot be shared between calls), masters it into an ISO
// with the given options, and returns the raw image bytes.
func finalizeWorkspace(t *testing.T, opts iso9660.FinalizeOptions) []byte {
	t.Helper()
	workspace := omitSortWorkspace(t)
	f, err := os.CreateTemp("", "iso_omit_sort")
	if err != nil {
		t.Fatalf("failed to create tmpfile: %v", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	b := file.New(f, false)
	fs, err := iso9660.Create(b, 0, 0, testISOBlockSize, workspace)
	if err != nil {
		t.Fatalf("failed to iso9660.Create: %v", err)
	}
	if err := fs.Finalize(opts); err != nil {
		t.Fatalf("unexpected error from Finalize: %v", err)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatalf("failed to read back image: %v", err)
	}
	return data
}

func isAscending(idents []string) bool {
	return sort.SliceIsSorted(idents, func(i, j int) bool {
		return bytes.Compare([]byte(idents[i]), []byte(idents[j])) < 0
	})
}

// TestFinalizeOmitVersionSuffix verifies that OmitVersionSuffix drops the ";1"
// suffix from every file identifier and drops the trailing "." for
// extensionless files, and that the default leaves both in place.
func TestFinalizeOmitVersionSuffix(t *testing.T) {
	t.Run("default keeps the version suffix", func(t *testing.T) {
		data := finalizeWorkspace(t, iso9660.FinalizeOptions{})
		loc, dl := rootDirRecord(t, data)
		idents := childIdents(parseDirRecords(t, data, loc, dl))

		want := map[string]bool{"A.TXT;1": true, "B.TXT;1": true, "M.;1": true, "ZETA.BIN;1": true}
		gotFiles := map[string]bool{}
		for _, id := range idents {
			if id == "SUB" {
				continue
			}
			gotFiles[id] = true
		}
		for id := range want {
			if !gotFiles[id] {
				t.Errorf("expected file identifier %q in root, got %v", id, idents)
			}
		}
	})

	t.Run("omit drops suffix and trailing dot", func(t *testing.T) {
		data := finalizeWorkspace(t, iso9660.FinalizeOptions{OmitVersionSuffix: true})
		loc, dl := rootDirRecord(t, data)
		recs := parseDirRecords(t, data, loc, dl)
		idents := childIdents(recs)

		for _, id := range idents {
			if bytes.ContainsRune([]byte(id), ';') {
				t.Errorf("identifier %q unexpectedly contains a version suffix", id)
			}
		}
		// the extensionless file must be a bare name, no trailing dot
		found := map[string]bool{}
		for _, id := range idents {
			found[id] = true
		}
		for _, want := range []string{"A.TXT", "B.TXT", "M", "ZETA.BIN"} {
			if !found[want] {
				t.Errorf("expected identifier %q, got %v", want, idents)
			}
		}
		if found["M."] {
			t.Errorf("extensionless file must not carry a trailing dot, got %v", idents)
		}

		// the same must hold recursively, e.g. in SUB/
		sub := findChildDir(t, recs, "SUB")
		subIdents := childIdents(parseDirRecords(t, data, sub.location, sub.dataLen))
		wantSub := map[string]bool{"ALPHA.DAT": true, "BETA.DAT": true, "GAMMA.DAT": true}
		for _, id := range subIdents {
			if !wantSub[id] {
				t.Errorf("unexpected SUB identifier %q, want one of %v", id, wantSub)
			}
		}
	})
}

// TestFinalizeSortDirectoryRecords verifies that SortDirectoryRecords emits
// records in ECMA-119 §9.3 order in every directory, that "." and ".." stay
// first, and that the default (unsorted) output is genuinely different — so the
// option is doing real work.
func TestFinalizeSortDirectoryRecords(t *testing.T) {
	t.Run("default is not sorted", func(t *testing.T) {
		data := finalizeWorkspace(t, iso9660.FinalizeOptions{})
		loc, dl := rootDirRecord(t, data)
		recs := parseDirRecords(t, data, loc, dl)
		sub := findChildDir(t, recs, "SUB")
		subIdents := childIdents(parseDirRecords(t, data, sub.location, sub.dataLen))

		// walk order in SUB is [GAMMA.DAT;1, ALPHA.DAT;1, BETA.DAT;1]
		// (on-disc byte order of the source names), which is not §9.3-ascending.
		if isAscending(subIdents) {
			t.Fatalf("expected default SUB records to be unsorted, but they were ascending: %v", subIdents)
		}
	})

	t.Run("sorted in every directory", func(t *testing.T) {
		data := finalizeWorkspace(t, iso9660.FinalizeOptions{SortDirectoryRecords: true})

		// walk the whole tree, asserting order and "."/".." placement at each dir
		loc, dl := rootDirRecord(t, data)
		type dirRef struct{ loc, dl uint32 }
		queue := []dirRef{{loc, dl}}
		visited := 0
		for len(queue) > 0 {
			d := queue[0]
			queue = queue[1:]
			recs := parseDirRecords(t, data, d.loc, d.dl)
			visited++

			if len(recs) < 2 || recs[0].ident != "\x00" || recs[1].ident != "\x01" {
				t.Fatalf("expected first two records to be '.' and '..', got %v", recs)
			}
			idents := childIdents(recs)
			if !isAscending(idents) {
				t.Errorf("directory records not in §9.3 order: %v", idents)
			}
			// enqueue child directories (skip self/parent)
			for _, r := range recs[2:] {
				if r.isDir {
					queue = append(queue, dirRef{r.location, r.dataLen})
				}
			}
		}
		if visited < 2 {
			t.Fatalf("expected to visit at least root and SUB, visited %d", visited)
		}
	})
}

// TestFinalizeOmitAndSortCombined exercises the two options together:
// version-less identifiers, §9.3-ordered. The sort key must be the omitted
// identifier, so ordering is consistent with the emitted names.
func TestFinalizeOmitAndSortCombined(t *testing.T) {
	data := finalizeWorkspace(t, iso9660.FinalizeOptions{
		OmitVersionSuffix:    true,
		SortDirectoryRecords: true,
	})

	loc, dl := rootDirRecord(t, data)
	recs := parseDirRecords(t, data, loc, dl)
	rootIdents := childIdents(recs)
	wantRoot := []string{"A.TXT", "B.TXT", "M", "SUB", "ZETA.BIN"}
	if !equalStrings(rootIdents, wantRoot) {
		t.Errorf("root identifiers = %v, want %v", rootIdents, wantRoot)
	}

	sub := findChildDir(t, recs, "SUB")
	subRecs := parseDirRecords(t, data, sub.location, sub.dataLen)
	subIdents := childIdents(subRecs)
	wantSub := []string{"ALPHA.DAT", "BETA.DAT", "GAMMA.DAT"}
	if !equalStrings(subIdents, wantSub) {
		t.Errorf("SUB identifiers = %v, want %v", subIdents, wantSub)
	}
	// no version suffix anywhere
	for _, id := range append(rootIdents, subIdents...) {
		if bytes.ContainsRune([]byte(id), ';') {
			t.Errorf("identifier %q unexpectedly carries a version suffix", id)
		}
	}
}

// TestFinalizeSortDirectoryRecordsJoliet verifies that SortDirectoryRecords
// orders the Joliet (supplementary) tree by its own UCS-2 identifier — case
// preserved — rather than by the primary tree's upper-cased 8.3 key.
//
// The workspace root's Joliet identifiers, in UCS-2 (code-point) order, are
// [B.TXT, SUB, Zeta.bin, a.txt, m] because uppercase letters sort below
// lowercase ('B'<'S'<'Z'<'a'<'m'). The primary tree's key would instead yield
// [A.TXT, B.TXT, M, SUB, ZETA.BIN]. The two orderings deliberately differ,
// which is the proof the Joliet-specific key is used.
func TestFinalizeSortDirectoryRecordsJoliet(t *testing.T) {
	data := finalizeWorkspace(t, iso9660.FinalizeOptions{
		Joliet:               true,
		SortDirectoryRecords: true,
	})

	loc, dl := jolietRootDirRecord(t, data)
	recs := parseDirRecords(t, data, loc, dl)

	if len(recs) < 2 || recs[0].ident != "\x00" || recs[1].ident != "\x01" {
		t.Fatalf("expected first two Joliet records to be '.' and '..', got %d records", len(recs))
	}

	rootIdents := childIdents(recs)
	wantRoot := []string{
		ucs2BE("B.TXT"), ucs2BE("SUB"), ucs2BE("Zeta.bin"), ucs2BE("a.txt"), ucs2BE("m"),
	}
	if !equalStrings(rootIdents, wantRoot) {
		t.Errorf("Joliet root order = %v, want case-preserved UCS-2 order %v",
			decodeUCS2Each(rootIdents), []string{"B.TXT", "SUB", "Zeta.bin", "a.txt", "m"})
	}
	if !isAscending(rootIdents) {
		t.Errorf("Joliet root records not ascending by UCS-2 identifier: %v", decodeUCS2Each(rootIdents))
	}
}

// decodeUCS2Each decodes big-endian UCS-2 identifier bytes back to strings, for
// readable failure messages only.
func decodeUCS2Each(idents []string) []string {
	out := make([]string, len(idents))
	for i, id := range idents {
		b := []byte(id)
		var sb []rune
		for j := 0; j+1 < len(b); j += 2 {
			sb = append(sb, rune(uint16(b[j])<<8|uint16(b[j+1])))
		}
		out[i] = string(sb)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
