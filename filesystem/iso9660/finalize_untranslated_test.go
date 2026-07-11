package iso9660_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
)

// These names are long, mixed-case, and — critically — the two directory names
// collide when translated to upper-cased 8.3 (both -> "ALPHA.COM"), so the
// default translation would truncate and rename them. UntranslatedFilenames
// must instead write them verbatim and distinct. The file name additionally
// exercises a preserved extension and the absence of a ";1" suffix.
const (
	untrDirA1 = "Alpha.Component_1234_v1_longsuffix_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	untrDirA2 = "Alpha.Component_1234_v2_longsuffix_yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy"
	untrFileB = "Beta.Manifest_longname_0123456789abcdef.MANIFEST"
)

// untranslatedWorkspace builds root/SUB/{untrDirA1/, untrDirA2/, untrFileB}.
func untranslatedWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sub := filepath.Join(dir, "SUB")
	if err := os.MkdirAll(filepath.Join(sub, untrDirA1), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", untrDirA1, err)
	}
	if err := os.MkdirAll(filepath.Join(sub, untrDirA2), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", untrDirA2, err)
	}
	if err := os.WriteFile(filepath.Join(sub, untrFileB), []byte("m"), 0o600); err != nil {
		t.Fatalf("write %s: %v", untrFileB, err)
	}
	return dir
}

// masterWorkspace masters workspace into an ISO with opts and returns the raw
// image bytes. Finalize consumes/deletes the workspace, so callers pass a fresh
// one per call.
func masterWorkspace(t *testing.T, workspace string, opts iso9660.FinalizeOptions) []byte {
	t.Helper()
	f, err := os.CreateTemp("", "iso_untranslated")
	if err != nil {
		t.Fatalf("create tmpfile: %v", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	b := file.New(f, false)
	fs, err := iso9660.Create(b, 0, 0, testISOBlockSize, workspace)
	if err != nil {
		t.Fatalf("iso9660.Create: %v", err)
	}
	if err := fs.Finalize(opts); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatalf("read back image: %v", err)
	}
	return data
}

// TestFinalizeUntranslatedFilenames verifies that UntranslatedFilenames writes
// the original names verbatim into the primary directory records: full length,
// mixed case, no ";1", and no 8.3 collision renaming. Combined with
// SortDirectoryRecords the records are §9.3-ordered by those verbatim names.
func TestFinalizeUntranslatedFilenames(t *testing.T) {
	data := masterWorkspace(t, untranslatedWorkspace(t), iso9660.FinalizeOptions{
		UntranslatedFilenames: true,
		SortDirectoryRecords:  true,
	})

	loc, dl := rootDirRecord(t, data)
	rootRecs := parseDirRecords(t, data, loc, dl)

	// root carries the un-truncated, un-versioned directory name verbatim
	sub := findChildDir(t, rootRecs, "SUB")
	subIdents := childIdents(parseDirRecords(t, data, sub.location, sub.dataLen))

	// verbatim names, in §9.3 order (Alpha<Beta; v1<v2)
	want := []string{untrDirA1, untrDirA2, untrFileB}
	if !equalStrings(subIdents, want) {
		t.Errorf("SUB identifiers =\n  %q\nwant\n  %q", subIdents, want)
	}
	if !isAscending(subIdents) {
		t.Errorf("SUB records not in §9.3 order: %q", subIdents)
	}
	// both 8.3-colliding directories survive verbatim and distinct (no renaming)
	if subIdents[0] == subIdents[1] {
		t.Errorf("colliding directories were not kept distinct: %q", subIdents)
	}
	// nothing carries a version suffix
	for _, id := range subIdents {
		if strings.Contains(id, ";") {
			t.Errorf("identifier %q unexpectedly carries a version suffix", id)
		}
	}
	// the mixed case of the source names is preserved (not upper-cased)
	if !strings.HasPrefix(subIdents[0], "Alpha.") {
		t.Errorf("expected preserved mixed case, got %q", subIdents[0])
	}
}

// TestFinalizeUntranslatedDefaultTranslates is the contrast case: without the
// option the same tree is upper-cased, 8.3-truncated, ;1-suffixed, and the two
// colliding directory names are renamed apart.
func TestFinalizeUntranslatedDefaultTranslates(t *testing.T) {
	data := masterWorkspace(t, untranslatedWorkspace(t), iso9660.FinalizeOptions{})

	loc, dl := rootDirRecord(t, data)
	sub := findChildDir(t, parseDirRecords(t, data, loc, dl), "SUB")
	subIdents := childIdents(parseDirRecords(t, data, sub.location, sub.dataLen))

	for _, id := range subIdents {
		if len(id) > 12 { // 8.3 + ";1" is at most 12 chars for a file, 8 for a dir
			t.Errorf("expected an 8.3-translated name, got long %q", id)
		}
		if strings.ContainsAny(id, "abcdefghijklmnopqrstuvwxyz") {
			t.Errorf("expected upper-cased name, got %q", id)
		}
	}
	// the two directories collided on "ALPHA" and must have been renamed apart
	dirs := map[string]int{}
	for _, r := range parseDirRecords(t, data, sub.location, sub.dataLen) {
		if r.isDir && r.ident != "\x00" && r.ident != "\x01" {
			dirs[r.ident]++
		}
	}
	if len(dirs) != 2 {
		t.Errorf("expected 2 distinct translated directory names, got %v", dirs)
	}
}

// TestFinalizeUntranslatedTooLong verifies that a name too long to fit an
// ISO9660 directory record is rejected with a clear error rather than
// overflowing the single-byte record-length field.
func TestFinalizeUntranslatedTooLong(t *testing.T) {
	dir := t.TempDir()
	// 222 bytes: one over the 221-byte identifier limit
	longName := strings.Repeat("a", 222)
	if err := os.WriteFile(filepath.Join(dir, longName), []byte("x"), 0o600); err != nil {
		t.Fatalf("write long name: %v", err)
	}

	f, err := os.CreateTemp("", "iso_untranslated_toolong")
	if err != nil {
		t.Fatalf("create tmpfile: %v", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	fs, err := iso9660.Create(file.New(f, false), 0, 0, testISOBlockSize, dir)
	if err != nil {
		t.Fatalf("iso9660.Create: %v", err)
	}
	err = fs.Finalize(iso9660.FinalizeOptions{UntranslatedFilenames: true})
	if err == nil {
		t.Fatal("expected Finalize to reject an over-length untranslated name")
	}
	if !strings.Contains(err.Error(), "at most 221 bytes") {
		t.Errorf("expected a length-limit error, got: %v", err)
	}
}

// TestFinalizeUntranslatedRejectsNonASCII verifies that a non-ASCII name is
// rejected with a clear error rather than crashing the verbatim encoder (which
// assumes one byte per character).
func TestFinalizeUntranslatedRejectsNonASCII(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "café.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write non-ascii name: %v", err)
	}

	f, err := os.CreateTemp("", "iso_untranslated_nonascii")
	if err != nil {
		t.Fatalf("create tmpfile: %v", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	fs, err := iso9660.Create(file.New(f, false), 0, 0, testISOBlockSize, dir)
	if err != nil {
		t.Fatalf("iso9660.Create: %v", err)
	}
	err = fs.Finalize(iso9660.FinalizeOptions{UntranslatedFilenames: true})
	if err == nil {
		t.Fatal("expected Finalize to reject a non-ASCII untranslated name")
	}
	if !strings.Contains(err.Error(), "ASCII") {
		t.Errorf("expected an ASCII-only error, got: %v", err)
	}
}

// TestFinalizeUntranslatedRejectsRockRidge verifies the unsupported combination
// is rejected up front rather than risking a malformed record.
func TestFinalizeUntranslatedRejectsRockRidge(t *testing.T) {
	f, err := os.CreateTemp("", "iso_untranslated_rr")
	if err != nil {
		t.Fatalf("create tmpfile: %v", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	fs, err := iso9660.Create(file.New(f, false), 0, 0, testISOBlockSize, "")
	if err != nil {
		t.Fatalf("iso9660.Create: %v", err)
	}
	err = fs.Finalize(iso9660.FinalizeOptions{UntranslatedFilenames: true, RockRidge: true})
	if err == nil {
		t.Fatal("expected Finalize to reject UntranslatedFilenames together with RockRidge")
	}
	if !strings.Contains(err.Error(), "RockRidge") {
		t.Errorf("expected a RockRidge-incompatibility error, got: %v", err)
	}
}

// TestFinalizeUntranslatedIndependentOfJoliet verifies that UntranslatedFilenames
// governs only the primary tree: the primary record carries the verbatim name
// with no ";1", while an independently-enabled Joliet SVD still carries the full
// name as UCS-2. (Uses a root-level long name because go-diskfs only exposes the
// Joliet extent correctly at the root.)
func TestFinalizeUntranslatedIndependentOfJoliet(t *testing.T) {
	const longName = "Long.Mixed-Case_Name_0123456789.dat"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, longName), []byte("x"), 0o600); err != nil {
		t.Fatalf("write %s: %v", longName, err)
	}
	data := masterWorkspace(t, dir, iso9660.FinalizeOptions{
		UntranslatedFilenames: true,
		Joliet:                true,
	})

	// primary: verbatim, no ";1"
	loc, dl := rootDirRecord(t, data)
	primary := childIdents(parseDirRecords(t, data, loc, dl))
	if !equalStrings(primary, []string{longName}) {
		t.Errorf("primary root identifiers = %q, want %q", primary, []string{longName})
	}

	// Joliet: full name as UCS-2, independent of the primary translation setting
	jloc, jdl := jolietRootDirRecord(t, data)
	joliet := childIdents(parseDirRecords(t, data, jloc, jdl))
	if !equalStrings(joliet, []string{ucs2BE(longName)}) {
		t.Errorf("Joliet root identifiers = %q, want UCS-2 %q", joliet, longName)
	}
}

// TestFinalizeUntranslatedNoVersionSuffixInRecords is a byte-level guard: with
// UntranslatedFilenames set, no primary directory record identifier contains a
// ';' anywhere in the image's directory extents.
func TestFinalizeUntranslatedNoVersionSuffixInRecords(t *testing.T) {
	data := masterWorkspace(t, untranslatedWorkspace(t), iso9660.FinalizeOptions{UntranslatedFilenames: true})

	loc, dl := rootDirRecord(t, data)
	type ref struct{ loc, dl uint32 }
	queue := []ref{{loc, dl}}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		for _, r := range parseDirRecords(t, data, d.loc, d.dl) {
			if r.ident == "\x00" || r.ident == "\x01" {
				continue
			}
			if bytes.ContainsRune([]byte(r.ident), ';') {
				t.Errorf("record %q carries a version suffix", r.ident)
			}
			if r.isDir {
				queue = append(queue, ref{r.location, r.dataLen})
			}
		}
	}
}
