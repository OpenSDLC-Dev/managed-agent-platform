package skills

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"testing"
)

const goodSkillMD = `---
name: financial-skill
description: Reads and explains financial statements.
license: Apache-2.0
---

# Financial skill

Instructions the model reads at Level 2.
`

func goodFiles() []File {
	return []File{
		{Path: "financial-skill/SKILL.md", Data: []byte(goodSkillMD)},
		{Path: "financial-skill/reference.md", Data: []byte("ratios cheat sheet")},
	}
}

func TestFromFilesHappy(t *testing.T) {
	b, err := FromFiles(goodFiles())
	if err != nil {
		t.Fatalf("FromFiles: %v", err)
	}
	if b.Name != "financial-skill" {
		t.Errorf("Name = %q", b.Name)
	}
	if b.Description != "Reads and explains financial statements." {
		t.Errorf("Description = %q", b.Description)
	}
	if b.Directory != "financial-skill" {
		t.Errorf("Directory = %q", b.Directory)
	}
	// The canonical zip holds exactly the uploaded files under the directory.
	zr, err := zip.NewReader(bytes.NewReader(b.Zip), int64(len(b.Zip)))
	if err != nil {
		t.Fatalf("read canonical zip: %v", err)
	}
	got := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		rc.Close()
		got[f.Name] = buf.String()
	}
	if len(got) != 2 || got["financial-skill/SKILL.md"] != goodSkillMD ||
		got["financial-skill/reference.md"] != "ratios cheat sheet" {
		t.Errorf("canonical zip contents = %v", got)
	}
}

func TestBundleDigest(t *testing.T) {
	b, err := FromFiles(goodFiles())
	if err != nil {
		t.Fatalf("FromFiles: %v", err)
	}
	sum := sha256.Sum256(b.Zip)
	if want := hex.EncodeToString(sum[:]); b.SHA256 != want {
		t.Errorf("SHA256 = %q, want %q", b.SHA256, want)
	}
	if b.SHA256 != Digest(b.Zip) {
		t.Errorf("SHA256 = %q, Digest = %q", b.SHA256, Digest(b.Zip))
	}
	// The canonical zip does not depend on part order, so neither does the
	// digest: the same content always records the same hash.
	files := goodFiles()
	files[0], files[1] = files[1], files[0]
	reordered, err := FromFiles(files)
	if err != nil {
		t.Fatalf("FromFiles(reordered): %v", err)
	}
	if reordered.SHA256 != b.SHA256 {
		t.Errorf("reordered SHA256 = %q, want %q", reordered.SHA256, b.SHA256)
	}
	// The zip form stores the upload verbatim, so its digest is the digest of
	// the bytes the client sent — which is what the download will serve.
	z, err := FromZip(b.Zip)
	if err != nil {
		t.Fatalf("FromZip: %v", err)
	}
	if z.SHA256 != Digest(b.Zip) {
		t.Errorf("FromZip SHA256 = %q, want %q", z.SHA256, Digest(b.Zip))
	}
}

func TestFromFilesIsDeterministic(t *testing.T) {
	a, err := FromFiles(goodFiles())
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// Same content, different part order: the archive must not depend on it.
	files := goodFiles()
	files[0], files[1] = files[1], files[0]
	b, err := FromFiles(files)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if !bytes.Equal(a.Zip, b.Zip) {
		t.Error("canonical zip bytes differ for identical content")
	}
}

func TestDirectoryUnderscoreCaseInsensitiveMatch(t *testing.T) {
	files := []File{{Path: "Financial_Skill/SKILL.md", Data: []byte(goodSkillMD)}}
	b, err := FromFiles(files)
	if err != nil {
		t.Fatalf("FromFiles: %v", err)
	}
	if b.Directory != "Financial_Skill" {
		t.Errorf("Directory = %q, want the uploaded spelling", b.Directory)
	}
}

func skillMD(name, description string) string {
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\nbody\n", name, description)
}

func TestFromFilesRejects(t *testing.T) {
	huge := make([]byte, MaxTotalBytes+1)
	cases := map[string][]File{
		"Empty":           {},
		"FlatWithoutName": {{Path: "SKILL.md", Data: []byte("---\ndescription: d\n---\n")}},
		"MixedTopLevelDirs": {
			{Path: "a/SKILL.md", Data: []byte(skillMD("a", "d"))},
			{Path: "b/notes.md", Data: []byte("x")},
		},
		"MissingSkillMD":    {{Path: "dir/notes.md", Data: []byte("x")}},
		"NestedSkillMDOnly": {{Path: "dir/sub/SKILL.md", Data: []byte(goodSkillMD)}},
		"DuplicatePath": {
			{Path: "financial-skill/SKILL.md", Data: []byte(goodSkillMD)},
			{Path: "financial-skill/SKILL.md", Data: []byte(goodSkillMD)},
		},
		"DotDotSegment":     {{Path: "financial-skill/../SKILL.md", Data: []byte(goodSkillMD)}},
		"AbsolutePath":      {{Path: "/financial-skill/SKILL.md", Data: []byte(goodSkillMD)}},
		"Backslash":         {{Path: `financial-skill\SKILL.md`, Data: []byte(goodSkillMD)}},
		"EmptySegment":      {{Path: "financial-skill//SKILL.md", Data: []byte(goodSkillMD)}},
		"TrailingSlash":     {{Path: "financial-skill/SKILL.md/", Data: []byte(goodSkillMD)}},
		"OversizedTotal":    {{Path: "financial-skill/SKILL.md", Data: []byte(goodSkillMD)}, {Path: "financial-skill/big.bin", Data: huge}},
		"FileBelowManifest": {{Path: "s/SKILL.md", Data: []byte(goodSkillMD)}, {Path: "s/SKILL.md/other", Data: []byte("x")}},
		"FileAsWrapper":     {{Path: "other", Data: []byte("extra")}, {Path: "other/SKILL.md", Data: []byte(goodSkillMD)}},
		"MixedLayout":       {{Path: "SKILL.md", Data: []byte(goodSkillMD)}, {Path: "s/z", Data: []byte("extra")}},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := FromFiles(files); err == nil {
				t.Error("FromFiles accepted an invalid upload")
			}
		})
	}
}

func TestFromFilesRejectsTooManyMembers(t *testing.T) {
	files := []File{{Path: "s/SKILL.md", Data: []byte(skillMD("s", "d"))}}
	for i := 0; i < MaxMembers; i++ {
		files = append(files, File{Path: fmt.Sprintf("s/f%d", i), Data: []byte("x")})
	}
	if _, err := FromFiles(files); err == nil {
		t.Error("FromFiles accepted more than MaxMembers files")
	}
}

func TestFrontmatterValidation(t *testing.T) {
	longDesc := strings.Repeat("d", 1025)
	okLongDesc := strings.Repeat("d", 1024)
	cases := map[string]struct {
		md string
		ok bool
	}{
		"NoFrontmatter":        {"# just markdown\n", false},
		"Unterminated":         {"---\nname: a\ndescription: d\n", false},
		"MissingName":          {"---\ndescription: d\n---\n", true},
		"MissingDescription":   {"---\nname: a\n---\n", false},
		"EmptyDescription":     {"---\nname: a\ndescription: \"\"\n---\n", false},
		"BadYAML":              {"---\nname: [\n---\n", false},
		"UppercaseName":        {skillMD("Financial", "d"), false},
		"NameWithSpace":        {"---\nname: my skill\ndescription: d\n---\n", false},
		"NameTooLong":          {skillMD(strings.Repeat("a", 65), "d"), false},
		"NameMaxLen":           {skillMD(strings.Repeat("a", 64), "d"), true},
		"ReservedClaude":       {skillMD("claude-helper", "d"), false},
		"ReservedAnthropic":    {skillMD("my-anthropic-skill", "d"), false},
		"DescriptionTooLong":   {skillMD("a", longDesc), false},
		"DescriptionMaxLen":    {skillMD("a", okLongDesc), true},
		"DescriptionXMLTag":    {skillMD("a", "use <thinking> tags"), false},
		"UnknownKeysTolerated": {"---\nname: a\ndescription: d\nallowed-tools: [bash]\nextra: 1\n---\n", true},
		"CRLFLineEndings":      {"---\r\nname: a\r\ndescription: d\r\n---\r\nbody\r\n", true},
		"NoBody":               {"---\nname: a\ndescription: d\n---", true},
		"LeadingBOM":           {"\ufeff---\nname: a\ndescription: d\n---\n", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := "a"
			if strings.Contains(tc.md, "name: "+strings.Repeat("a", 64)) {
				dir = strings.Repeat("a", 64)
			}
			_, err := FromFiles([]File{{Path: dir + "/SKILL.md", Data: []byte(tc.md)}})
			if tc.ok && err != nil {
				t.Errorf("rejected a valid SKILL.md: %v", err)
			}
			if !tc.ok && err == nil {
				t.Error("accepted an invalid SKILL.md")
			}
		})
	}
}

// TestAMissingNameFallsBackToTheDirectory pins the reference's fallback for a
// frontmatter with no name (2026-09-12-followups skills-api.json #7, #17, #25
// `rec.skill-upload.*.missing-name`): the manifest
// `rec-followup-upload/SKILL.md` reading only `description: Missing required
// name.` resolved to a version named `rec-followup-upload`, on both forms
// here. The fallback is judged as a frontmatter name is, so a directory over
// the cap is the *LengthError the routes answer the reference's sentence for,
// and one outside the pattern, or carrying a reserved word, is refused, saying
// the name came from the directory.
func TestAMissingNameFallsBackToTheDirectory(t *testing.T) {
	const md = "---\ndescription: Missing required name.\n---\nSynthetic fixture.\n"
	for form, build := range map[string]func() (*Bundle, error){
		"files": func() (*Bundle, error) {
			return FromFiles([]File{{Path: "rec-followup-upload/SKILL.md", Data: []byte(md)}})
		},
		"zip": func() (*Bundle, error) {
			return FromZip(buildZip(t, map[string]string{"rec-followup-upload/SKILL.md": md}))
		},
	} {
		b, err := build()
		if err != nil {
			t.Fatalf("%s: a nameless SKILL.md refused: %v", form, err)
		}
		if b.Name != "rec-followup-upload" || b.Description != "Missing required name." || b.Directory != "rec-followup-upload" {
			t.Errorf("%s: resolved name %q, description %q, directory %q", form, b.Name, b.Description, b.Directory)
		}
	}

	long := strings.Repeat("a", 65)
	_, err := FromFiles([]File{{Path: long + "/SKILL.md", Data: []byte(md)}})
	var tooLong *LengthError
	if !errors.As(err, &tooLong) || tooLong.Field != "name" {
		t.Errorf("a 65-character directory as the name: err = %v, want the name's *LengthError", err)
	}
	// The directory retains the catalog normalization, so one that would
	// name a SKILL.md carrying a name names one without it.
	b, err := FromFiles([]File{{Path: "My_Skill/SKILL.md", Data: []byte(md)}})
	if err != nil || b.Name != "my-skill" || b.Directory != "My_Skill" {
		t.Errorf("My_Skill/: bundle %+v, err %v; want the name my-skill", b, err)
	}
	// A refusal of a name the client never wrote says where it came from.
	for dir, want := range map[string]string{
		"my skill":      `name "my skill" must contain only lowercase letters, digits, and hyphens (name taken from the directory, as SKILL.md has none)`,
		"claude-helper": `name must not contain the reserved word "claude" (name taken from the directory, as SKILL.md has none)`,
	} {
		if _, err := FromFiles([]File{{Path: dir + "/SKILL.md", Data: []byte(md)}}); err == nil || err.Error() != want {
			t.Errorf("directory %q: err = %v, want %q", dir, err, want)
		}
	}
	if _, err := FromFiles([]File{{Path: "a/SKILL.md", Data: []byte("---\nname: a\n---\n")}}); err == nil ||
		err.Error() != "SKILL.md frontmatter is missing description" {
		t.Errorf("a missing description: err = %v, want this platform's refusal (no fallback recorded)", err)
	}
}

// TestFrontmatterLengthRefusal pins the over-cap refusal: a *LengthError, so
// the upload routes can answer the reference's sentence for it, whose own
// message names the field and cap that sentence does not.
func TestFrontmatterLengthRefusal(t *testing.T) {
	for _, tc := range []struct {
		md, field string
		limit     int
		want      string
	}{
		{skillMD(strings.Repeat("a", 65), "d"), "name", 64, "name must be at most 64 characters"},
		{skillMD("a", strings.Repeat("d", 1025)), "description", 1024, "description must be at most 1024 characters"},
	} {
		_, err := FromFiles([]File{{Path: "a/SKILL.md", Data: []byte(tc.md)}})
		var tooLong *LengthError
		if !errors.As(err, &tooLong) || err.Error() != tc.want {
			t.Errorf("%s over its cap: err = %v, want a *LengthError reading %q", tc.field, err, tc.want)
			continue
		}
		if tooLong.Field != tc.field || tooLong.Limit != tc.limit {
			t.Errorf("LengthError = %+v, want field %q, limit %d", *tooLong, tc.field, tc.limit)
		}
	}

	// 33 'é' are 33 characters in 66 bytes: under the name's cap in
	// characters, over it in bytes. The pattern refuses them first, so the
	// cap never speaks of characters it did not count.
	name := strings.Repeat("é", 33)
	_, err := FromFiles([]File{{Path: "a/SKILL.md", Data: []byte(skillMD(name, "d"))}})
	var tooLong *LengthError
	if want := fmt.Sprintf("name %q must contain only lowercase letters, digits, and hyphens", name); errors.As(err, &tooLong) ||
		err == nil || err.Error() != want {
		t.Errorf("33 'é' name: err = %v, want %q", err, want)
	}
}

func buildZip(t *testing.T, entries map[string]string, dirs ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, d := range dirs {
		if _, err := w.Create(d); err != nil {
			t.Fatalf("create dir entry: %v", err)
		}
	}
	// Deterministic order for the test's own sanity.
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f, err := w.Create(n)
		if err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
		if _, err := f.Write([]byte(entries[n])); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestFromZipHappy(t *testing.T) {
	data := buildZip(t, map[string]string{
		"financial-skill/SKILL.md":     goodSkillMD,
		"financial-skill/reference.md": "notes",
	}, "financial-skill/")
	b, err := FromZip(data)
	if err != nil {
		t.Fatalf("FromZip: %v", err)
	}
	if b.Name != "financial-skill" || b.Directory != "financial-skill" {
		t.Errorf("Name/Directory = %q/%q", b.Name, b.Directory)
	}
	// The uploaded archive is stored verbatim (the download endpoint streams
	// the stored object unmodified).
	if !bytes.Equal(b.Zip, data) {
		t.Error("FromZip did not keep the original archive bytes")
	}
}

func TestFromZipRejects(t *testing.T) {
	cases := map[string][]byte{
		"NotAZip":                  []byte("PK but not really"),
		"DuplicateManifest":        zipOf(t, [2]string{"financial-skill/SKILL.md", goodSkillMD}, [2]string{"financial-skill/SKILL.md", goodSkillMD}),
		"CompetingManifests":       buildZip(t, map[string]string{"a/SKILL.md": goodSkillMD, "b/SKILL.md": goodSkillMD}),
		"FileBelowFlatManifest":    buildZip(t, map[string]string{"SKILL.md": goodSkillMD, "SKILL.md/child": "x", "aux.py": "pass"}),
		"FileBelowWrappedManifest": buildZip(t, map[string]string{"s/SKILL.md": goodSkillMD, "s/SKILL.md/child": "x"}),
		"FileAsWrapper":            buildZip(t, map[string]string{"s": "file", "s/SKILL.md": goodSkillMD}),
		"TwoTopLevel":              buildZip(t, map[string]string{"a/SKILL.md": goodSkillMD, "b/x": "y"}),
		"MissingSkillMD": buildZip(t, map[string]string{
			"financial-skill/notes.md": "x",
		}),
		"DotDotMember":   buildZip(t, map[string]string{"financial-skill/SKILL.md": goodSkillMD, "financial-skill/../x": "y"}),
		"AbsoluteMember": buildZip(t, map[string]string{"/financial-skill/SKILL.md": goodSkillMD}),
		"BackslashMember": buildZip(t, map[string]string{
			`financial-skill\SKILL.md`: goodSkillMD,
		}),
		"Empty": buildZip(t, map[string]string{}),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := FromZip(data); err == nil {
				t.Error("FromZip accepted an invalid archive")
			}
		})
	}
}

func TestFromZipRejectsNonPlainSkillMD(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      fs.FileMode
		want      string
		competing bool
	}{
		{"Symlink", 0o777 | fs.ModeSymlink, "archives must not contain symbolic links", false},
		{"Device", 0o644 | fs.ModeDevice, "SKILL.md must be a regular file", false},
		{"CompetingSymlinkManifest", 0o777 | fs.ModeSymlink, "SKILL.md not found in uploaded files", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := zip.NewWriter(&buf)
			if tc.competing {
				other, err := w.Create("other/SKILL.md")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := other.Write([]byte(goodSkillMD)); err != nil {
					t.Fatal(err)
				}
			}
			h := &zip.FileHeader{Name: "financial-skill/SKILL.md", Method: zip.Deflate}
			h.SetMode(tc.mode)
			h.CreatorVersion = 3 << 8 // Unix host
			f, err := w.CreateHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write([]byte(goodSkillMD)); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := FromZip(buf.Bytes()); err == nil || err.Error() != tc.want {
				t.Errorf("FromZip = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestFromZipRejectsDeclaredSizeOverTotal(t *testing.T) {
	big := bytes.Repeat([]byte{0}, MaxTotalBytes+1) // compresses to almost nothing
	data := buildZip(t, map[string]string{
		"s/SKILL.md": skillMD("s", "d"),
		"s/big.bin":  string(big),
	})
	if _, err := FromZip(data); err == nil {
		t.Error("FromZip accepted an archive whose declared sizes exceed the total cap")
	}
}

func TestFromZipRejectsTooManyMembers(t *testing.T) {
	entries := map[string]string{"s/SKILL.md": skillMD("s", "d")}
	for i := 0; i <= MaxMembers; i++ {
		entries[fmt.Sprintf("s/f%d", i)] = "x"
	}
	if _, err := FromZip(buildZip(t, entries)); err == nil {
		t.Error("FromZip accepted more than MaxMembers entries")
	}
}

func TestUploadManifestName(t *testing.T) {
	for _, prefix := range []string{"", "other-dir/"} {
		files := []File{{Path: prefix + "SKILL.md", Data: []byte(goodSkillMD)}}
		b, err := FromFiles(files)
		if err != nil {
			t.Fatal(err)
		}
		z, err := FromZip(b.Zip)
		if err != nil {
			t.Fatal(err)
		}
		for _, bundle := range []*Bundle{b, z} {
			if bundle.Name != "financial-skill" || bundle.Directory != strings.TrimSuffix(prefix, "/") {
				t.Errorf("name %q directory %q", bundle.Name, bundle.Directory)
			}
		}
		if _, err := FromCatalog(files); err == nil {
			t.Errorf("catalog accepted %q", files[0].Path)
		}
	}
}

func TestInstallFIFOManifest(t *testing.T) {
	for _, prefix := range []string{"", "other/"} {
		for _, extra := range []bool{false, true} {
			var buf bytes.Buffer
			w := zip.NewWriter(&buf)
			add := func(name string, mode fs.FileMode, data string) {
				t.Helper()
				h := &zip.FileHeader{Name: prefix + name, Method: zip.Deflate}
				h.SetMode(mode | 0644)
				f, err := w.CreateHeader(h)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Write([]byte(data)); err != nil {
					t.Fatal(err)
				}
			}
			add("SKILL.md", fs.ModeNamedPipe, goodSkillMD)
			if extra {
				add("scripts/x.py", 0, "source")
				add("link", fs.ModeSymlink, "SKILL.md")
				add("docs/unused", fs.ModeNamedPipe, "unused")
				add("docs/SKILL.md", fs.ModeNamedPipe, "nested")
				if prefix != "" {
					// An ignored link outside the wrapper does not select a different manifest.
					h := &zip.FileHeader{Name: "link-outside"}
					h.SetMode(fs.ModeSymlink | 0777)
					f, err := w.CreateHeader(h)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := f.Write([]byte(prefix + "SKILL.md")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			b, err := FromZip(buf.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			if b.Name != "financial-skill" || !bytes.Equal(b.Zip, buf.Bytes()) {
				t.Fatalf("original archive or name changed: %q", b.Name)
			}
			if _, err := extractWithLimits(b.Zip, MaxMembers, int64(len(goodSkillMD)-1)); err == nil {
				t.Error("manifest did not count against the extracted size")
			}
			files, err := Extract(b.Zip)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) == 0 || files[0].Path != "SKILL.md" || string(files[0].Data) != goodSkillMD {
				t.Fatalf("missing manifest for %q: %v", prefix, files)
			}
			if extra {
				if len(files) != 2 || files[1].Path != "scripts/x.py" || string(files[1].Data) != "source" {
					t.Fatalf("unexpected extra members for %q: %v", prefix, files)
				}
			} else if len(files) != 1 {
				t.Fatalf("unexpected files %v", files)
			}
		}
	}
}
