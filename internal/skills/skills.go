// Package skills validates and materializes uploaded skills. A manifest
// can be at the root or one directory below it.
package skills

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	// MaxTotalBytes caps a skill's total uncompressed content (the
	// skills-guide's published 30 MB bundle limit).
	MaxTotalBytes = 30 << 20
	// MaxMembers caps the file count, matching the reference worker's own
	// extraction guard (checked against anthropic-sdk-go v1.70.1 —
	// skillarchive.go skillArchiveMaxMembers).
	MaxMembers = 10000

	maxNameLen        = 64
	maxDescriptionLen = 1024
	skillMDName       = "SKILL.md"
)

// File is one uploaded file: a slash-separated path as sent by the client
// ("financial-skill/SKILL.md") and its content.
type File struct {
	Path string
	Data []byte
}

// Bundle is a validated upload: the SKILL.md frontmatter extraction plus the
// canonical archive the registry stores and later materializes into sandboxes.
// SHA256 is Digest(Zip), recorded beside the metadata so materialization can
// prove the object it reads back is the archive that was validated here.
type Bundle struct {
	Name        string
	Description string
	Directory   string
	Zip         []byte
	SHA256      string
}

var nameRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// xmlTagRe spots XML-shaped tags, which the skills-guide forbids in the
// description (they would collide with the model's prompt markup). A bare "<"
// in prose stays legal.
var xmlTagRe = regexp.MustCompile(`</?[a-zA-Z][^>]*>`)

// FromCatalog keeps operator imports tied to their catalog directory.
// Public uploads use the name declared in the manifest.
func FromCatalog(files []File) (*Bundle, error) {
	b, err := FromFiles(files)
	if err != nil {
		return nil, err
	}
	if normName(b.Directory) != b.Name {
		return nil, fmt.Errorf("top-level directory %q does not match the skill name %q", b.Directory, b.Name)
	}
	return b, nil
}

// FromFiles validates the loose-files upload form and builds the canonical
// zip. Part order does not affect the archive bytes.
func FromFiles(files []File) (*Bundle, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("no files uploaded")
	}
	if len(files) > MaxMembers {
		return nil, fmt.Errorf("upload has %d files; the maximum is %d", len(files), MaxMembers)
	}
	names := make([]string, 0, len(files))
	seen := make(map[string]bool, len(files))
	var total int64
	for _, f := range files {
		if err := checkPath(f.Path); err != nil {
			return nil, err
		}
		names = append(names, f.Path)
		if seen[f.Path] {
			return nil, fmt.Errorf("duplicate file %q", f.Path)
		}
		seen[f.Path] = true
		total += int64(len(f.Data))
	}
	if total > MaxTotalBytes {
		return nil, fmt.Errorf("upload is %d bytes; the maximum total is %d", total, MaxTotalBytes)
	}
	dir := topDir(names)
	if (dir == "" && len(files) > 1) || seen[dir] {
		return nil, fmt.Errorf("all files must share one top-level directory")
	}
	manifest := path.Join(dir, skillMDName)
	var skillMD []byte
	for _, f := range files {
		if strings.HasPrefix(f.Path, manifest+"/") {
			return nil, fmt.Errorf("file %q conflicts with the manifest", f.Path)
		}
		if f.Path == manifest {
			skillMD = f.Data
		}
	}
	if skillMD == nil {
		return nil, fmt.Errorf("SKILL.md not found in uploaded files")
	}
	name, description, err := parseFrontmatter(skillMD, dir)
	if err != nil {
		return nil, err
	}

	// Canonical zip: entries sorted by path, no timestamps, so identical
	// content always stores identical bytes.
	sorted := make([]File, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range sorted {
		fw, err := w.CreateHeader(&zip.FileHeader{Name: f.Path, Method: zip.Deflate})
		if err != nil {
			return nil, fmt.Errorf("archive %q: %v", f.Path, err)
		}
		if _, err := fw.Write(f.Data); err != nil {
			return nil, fmt.Errorf("archive %q: %v", f.Path, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %v", err)
	}
	zipped := buf.Bytes()
	return &Bundle{Name: name, Description: description, Directory: dir,
		Zip: zipped, SHA256: Digest(zipped)}, nil
}

// FromZip validates the zip upload form. The original bytes are kept verbatim
// as the stored archive — the download endpoint streams them unmodified.
func FromZip(data []byte) (*Bundle, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf(`archive must be a readable, unencrypted zip using "DEFLATE" or "STORE" compression`)
	}
	if len(zr.File) == 0 {
		return nil, fmt.Errorf("zip archive is empty")
	}
	if len(zr.File) > MaxMembers {
		return nil, fmt.Errorf("zip archive has %d entries; the maximum is %d", len(zr.File), MaxMembers)
	}
	dir, err := archiveDirectory(zr.File)
	if err != nil {
		return nil, err
	}
	var total uint64
	for _, f := range zr.File {
		if !strings.HasSuffix(f.Name, "/") {
			if f.UncompressedSize64 > MaxTotalBytes-total {
				return nil, fmt.Errorf("archive content exceeds the %d-byte limit", MaxTotalBytes)
			}
			total += f.UncompressedSize64
		}
	}
	manifest := path.Join(dir, skillMDName)
	var skillMD *zip.File
	for _, f := range zr.File {
		if f.Name == dir && !f.Mode().IsDir() {
			return nil, fmt.Errorf("file %q conflicts with the skill directory", dir)
		}
		if f.Mode().IsRegular() && strings.HasPrefix(f.Name, manifest+"/") {
			return nil, fmt.Errorf("file %q conflicts with the manifest", f.Name)
		}
		if f.Name == manifest {
			if skillMD != nil {
				return nil, fmt.Errorf("duplicate file %q", manifest)
			}
			skillMD = f
		}
	}
	if skillMD == nil {
		return nil, fmt.Errorf("SKILL.md not found in uploaded files")
	}
	// Upload and installation agree on the one non-regular member
	// whose content is used. No special filesystem object is created.
	if skillMD.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("archives must not contain symbolic links")
	}
	if !materializeMember(skillMD, skillMDName) {
		return nil, fmt.Errorf("%s must be a regular file", skillMDName)
	}
	rc, err := skillMD.Open()
	if err != nil {
		return nil, fmt.Errorf("read %s: %v", skillMDName, err)
	}
	defer rc.Close()
	// LimitReader guards against an archive whose declared sizes lie.
	md, err := io.ReadAll(io.LimitReader(rc, MaxTotalBytes+1))
	if err != nil || len(md) > MaxTotalBytes {
		return nil, fmt.Errorf("read %s: content does not match the archive's declared size", skillMDName)
	}
	name, description, err := parseFrontmatter(md, dir)
	if err != nil {
		return nil, err
	}
	return &Bundle{Name: name, Description: description, Directory: dir,
		Zip: data, SHA256: Digest(data)}, nil
}

// checkPath validates a relative member name before wrapper detection.
func checkPath(p string) error {
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return fmt.Errorf("file path is not valid UTF-8 text")
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("file path %q must use forward slashes", p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("file path %q contains an empty, relative, or parent segment", p)
		}
	}
	return nil
}

// normName supplies a fallback name from the directory: lower case,
// '_' read as '-'.
func normName(s string) string { return strings.ReplaceAll(strings.ToLower(s), "_", "-") }

// LengthError refuses a frontmatter name or description over its cap. It is a
// type so the upload routes can answer the reference's one sentence for both
// fields, which names neither (#540); its own message names both, for every
// caller that logs it — the operator importer among them.
type LengthError struct {
	Field string // "name" or "description"
	Limit int
}

func (e *LengthError) Error() string {
	return fmt.Sprintf("%s must be at most %d characters", e.Field, e.Limit)
}

// A directory can supply a missing name. Its normalization is inferred
// from the existing catalog convention. Descriptions have no fallback.
func parseFrontmatter(md []byte, dir string) (name, description string, err error) {
	body, ok := frontmatterBlock(md)
	if !ok {
		return "", "", fmt.Errorf("%s must open with a --- YAML frontmatter block", skillMDName)
	}
	var fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal(body, &fm); err != nil {
		return "", "", fmt.Errorf("%s frontmatter is not valid YAML", skillMDName)
	}
	from := ""
	if fm.Name == "" {
		if dir == "" {
			return "", "", fmt.Errorf("%s frontmatter is missing name", skillMDName)
		}
		fm.Name, from = normName(dir), " (name taken from the directory, as "+skillMDName+" has none)"
	}
	// The pattern first: it admits ASCII alone, so the cap after it counts
	// characters and bytes alike, as its refusal says.
	if !nameRe.MatchString(fm.Name) {
		return "", "", fmt.Errorf("name %q must contain only lowercase letters, digits, and hyphens%s", fm.Name, from)
	}
	if len(fm.Name) > maxNameLen {
		return "", "", &LengthError{Field: "name", Limit: maxNameLen}
	}
	for _, reserved := range []string{"anthropic", "claude"} {
		if strings.Contains(fm.Name, reserved) {
			return "", "", fmt.Errorf("name must not contain the reserved word %q%s", reserved, from)
		}
	}
	if fm.Description == "" {
		return "", "", fmt.Errorf("%s frontmatter is missing description", skillMDName)
	}
	if !utf8.ValidString(fm.Description) || strings.ContainsRune(fm.Description, 0) {
		return "", "", fmt.Errorf("description is not valid UTF-8 text")
	}
	if utf8.RuneCountInString(fm.Description) > maxDescriptionLen {
		return "", "", &LengthError{Field: "description", Limit: maxDescriptionLen}
	}
	if xmlTagRe.MatchString(fm.Description) {
		return "", "", fmt.Errorf("description must not contain XML tags")
	}
	return fm.Name, fm.Description, nil
}

// frontmatterBlock returns the YAML between the opening --- line and the
// closing --- line (which may sit at EOF without a trailing newline). A
// leading UTF-8 BOM is tolerated — some Windows editors emit one, and it is
// not a reason to reject an otherwise-valid SKILL.md.
func frontmatterBlock(md []byte) ([]byte, bool) {
	s := strings.TrimPrefix(string(md), "\ufeff")
	line, rest, ok := strings.Cut(s, "\n")
	if !ok || strings.TrimRight(line, "\r") != "---" {
		return nil, false
	}
	var b strings.Builder
	for rest != "" {
		line, next, _ := strings.Cut(rest, "\n")
		if strings.TrimRight(line, "\r") == "---" {
			return []byte(b.String()), true
		}
		b.WriteString(line)
		b.WriteString("\n")
		rest = next
	}
	return nil, false
}
