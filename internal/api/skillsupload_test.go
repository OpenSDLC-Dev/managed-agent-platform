package api_test

import (
	"archive/zip"
	"bytes"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/skills"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// The create form's GA shape (plan 39 decisions 7 and 8), every case a byte the
// 2026-09-04 recording observed rather than a reading of the SDK types.

// TestSkillCreateDisplayName pins the field name, its derivation, its cap and
// the uniqueness that went with the rename [2, 3, 4, 6, 7].
func TestSkillCreateDisplayName(t *testing.T) {
	s := newTestServer(t)

	ct, body := skillFormRaw(t, skillMDPart(), [2]string{"display_name", "Quarterly Reports"})
	status, obj := s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK || obj["display_name"] != "Quarterly Reports" {
		t.Fatalf("create with display_name: %d %v", status, obj)
	}

	// The same name again: display_name is not unique. Refusing a create the
	// reference accepts is a harder break than accepting one it refuses.
	ct, body = skillFormRaw(t, skillMDPart(), [2]string{"display_name", "Quarterly Reports"})
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK || obj["display_name"] != "Quarterly Reports" {
		t.Fatalf("duplicate display_name: %d %v", status, obj)
	}

	// Omitted: derived from the SKILL.md frontmatter name.
	ct, body = skillFormRaw(t, skillMDPart())
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK || obj["display_name"] != "financial-skill" {
		t.Fatalf("derived display_name: %d %v", status, obj)
	}

	// 255 characters is accepted; 256 gets the reference's own sentence.
	ct, body = skillFormRaw(t, skillMDPart(), [2]string{"display_name", strings.Repeat("n", 255)})
	if status, obj := s.doForm("POST", "/v1/skills", ct, body); status != http.StatusOK {
		t.Fatalf("255-character display_name: %d %v", status, obj)
	}
	ct, body = skillFormRaw(t, skillMDPart(), [2]string{"display_name", strings.Repeat("n", 256)})
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	wantErrMsg(t, status, obj, http.StatusBadRequest, "invalid_request_error",
		"display_name must be at most 255 characters long")

	// The unit is characters, as the sentence says: 255 CJK ones are 765 bytes
	// and still accepted, whole, and 256 are still the refusal. The rows above
	// cannot see this — in ASCII the two units coincide.
	cjk := strings.Repeat("名", 255)
	ct, body = skillFormRaw(t, skillMDPart(), [2]string{"display_name", cjk})
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK {
		t.Fatalf("255-character multi-byte display_name: %d %v", status, obj)
	}
	if obj["display_name"] != cjk {
		t.Errorf("display_name round-tripped as %d characters, want the 255 sent",
			utf8.RuneCountInString(obj["display_name"].(string)))
	}
	ct, body = skillFormRaw(t, skillMDPart(), [2]string{"display_name", strings.Repeat("名", 256)})
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	wantErrMsg(t, status, obj, http.StatusBadRequest, "invalid_request_error",
		"display_name must be at most 255 characters long")
}

// TestSkillCreateIgnoresUnknownFormParts pins decision 8: a stray display_title
// part is ignored and the name still derives from the frontmatter [5]. The
// reference ignores description and xyzzy the same way, so the rule this pins
// extrapolates from three observed names rather than from one.
func TestSkillCreateIgnoresUnknownFormParts(t *testing.T) {
	s := newTestServer(t)

	ct, body := skillFormRaw(t, skillMDPart(),
		[2]string{"display_title", "Ignored Title"}, [2]string{"nope", "x"})
	status, obj := s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK {
		t.Fatalf("create carrying a stray display_title part: %d %v", status, obj)
	}
	if obj["display_name"] != "financial-skill" {
		t.Errorf("display_name = %v, want the frontmatter name — the display_title part is ignored, not honored",
			obj["display_name"])
	}
	if _, ok := obj["display_title"]; ok {
		t.Errorf("display_title survived on the wire: %v", obj)
	}

	// The version form has no display_name of its own, so a client that sends
	// one gets the same tolerance rather than a rejection.
	id, _ := obj["id"].(string)
	ct, body = skillFormRaw(t, skillMDPart(), [2]string{"display_name", "ignored on this form"})
	if status, obj := s.doForm("POST", "/v1/skills/"+id+"/versions", ct, body); status != http.StatusOK {
		t.Fatalf("version create carrying a display_name part: %d %v", status, obj)
	}
}

// TestSkillCreateRequiresFilesPart pins the one part that is still required,
// with the reference's message: a form with no file part [11], and a part named
// bare "files" [8], which is not files[] and so is ignored into the same state.
func TestSkillCreateRequiresFilesPart(t *testing.T) {
	s := newTestServer(t)
	const want = "files[]: Field required"

	ct, body := skillFormRaw(t, nil, [2]string{"display_name", "no files"})
	status, obj := s.doForm("POST", "/v1/skills", ct, body)
	wantErrMsg(t, status, obj, http.StatusBadRequest, "invalid_request_error", want)

	ct, body = skillFormRaw(t, []skillFilePart{{"files", "financial-skill/SKILL.md", testSkillMD}})
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	wantErrMsg(t, status, obj, http.StatusBadRequest, "invalid_request_error", want)

	if n := s.blobs.Len(); n != 0 {
		t.Errorf("refused uploads left %d objects in storage", n)
	}
}

// TestSkillUploadRefusesInReferenceWords pins the bundle refusals the
// reference was recorded wording on both upload routes (2026-09-12-followups
// skills-api.json). A frontmatter name or description over its cap gets one
// sentence for both [8 `rec.skill-upload.create.long-name`, 9
// `rec.skill-upload.create.long-description`, 18 and 19 the version twins],
// naming neither the field nor the cap, so the rejection log line carries
// both. A manifest stored as a symbolic link gets the archive-wide sentence
// [5 and 15], even when the archive has no wrapper directory.
func TestSkillUploadRefusesInReferenceWords(t *testing.T) {
	s := newTestServer(t)
	skillID, _ := s.createSkill(t)["id"].(string)
	routes := map[string]string{"create": "/v1/skills", "version": "/v1/skills/" + skillID + "/versions"}

	longName := strings.Repeat("x", 65)
	for _, tc := range []struct {
		name  string
		file  upFile
		field string
		limit int
	}{
		// The recorded long-name manifest used CRLF line endings; so does this.
		{"long-name", upFile{longName + "/SKILL.md",
			"---\r\nname: " + longName + "\r\ndescription: d\r\n---\r\n"}, "name", 64},
		{"long-description", upFile{"financial-skill/SKILL.md",
			"---\nname: financial-skill\ndescription: " + strings.Repeat("d", 1025) + "\n---\n"}, "description", 1024},
	} {
		for route, path := range routes {
			t.Run(route+"_"+tc.name, func(t *testing.T) {
				logs := captureLogs(t, slog.LevelInfo)
				ct, body := skillForm(t, nil, []upFile{tc.file})
				status, obj := s.doForm("POST", path, ct, body)
				wantErrMsg(t, status, obj, http.StatusBadRequest, "invalid_request_error",
					"`name` and `description` must resolve from `SKILL.md` frontmatter or its fallbacks, within their length limits")
				line := ""
				for _, l := range strings.Split(logs(), "\n") {
					if strings.Contains(l, "skill upload rejected") {
						line = l
					}
				}
				for _, want := range []string{
					`reason="` + tc.field + " must be at most " + strconv.Itoa(tc.limit) + ` characters"`,
					"request_id=" + obj["request_id"].(string)} {
					if !strings.Contains(line, want) {
						t.Errorf("rejection log line %q lacks %q", line, want)
					}
				}
			})
		}
	}

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "SKILL.md", Method: zip.Deflate}
	h.SetMode(0o777 | fs.ModeSymlink)
	h.CreatorVersion = 3 << 8 // Unix host, so the type bits are read
	f, err := w.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(testSkillMD)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for route, path := range routes {
		t.Run(route+"_symlink-manifest", func(t *testing.T) {
			ct, body := skillForm(t, nil, []upFile{{"symlink-manifest.zip", buf.String()}})
			status, obj := s.doForm("POST", path, ct, body)
			wantErrMsg(t, status, obj, http.StatusBadRequest, "invalid_request_error",
				"archives must not contain symbolic links")
		})
	}

	if n := s.blobs.Len(); n != 1 {
		t.Errorf("refused uploads left %d objects in storage, want only the fixture skill's", n)
	}
}

// TestSkillUploadResolvesAMissingNameFromTheDirectory pins the reference's
// fallback on both upload routes (2026-09-12-followups skills-api.json #7
// `rec.skill-upload.create.missing-name`, #17 `.version.missing-name`, #25
// `.read-version.missing-name`): a manifest under `rec-followup-upload/`
// whose frontmatter carries only a description is accepted, the skill keeps
// the display_name sent, and the version is named after the directory.
func TestSkillUploadResolvesAMissingNameFromTheDirectory(t *testing.T) {
	s := newTestServer(t)
	nameless := []upFile{{"rec-followup-upload/SKILL.md", "---\ndescription: Missing required name.\n---\nSynthetic fixture.\n"}}
	display := "rec-followup-missing-name"

	ct, body := skillForm(t, &display, nameless)
	status, obj := s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK || obj["display_name"] != display {
		t.Fatalf("create with a nameless SKILL.md: %d %v", status, obj)
	}
	id, _ := obj["id"].(string)
	version, _ := obj["latest_version_id"].(string)
	status, obj = s.do("GET", "/v1/skills/"+id+"/versions/"+version, nil)
	if status != http.StatusOK || obj["name"] != "rec-followup-upload" || obj["description"] != "Missing required name." {
		t.Fatalf("the created version: %d %v, want name rec-followup-upload", status, obj)
	}

	// A new version of a skill already named after the directory.
	ct, body = skillForm(t, nil, []upFile{{"rec-followup-upload/SKILL.md",
		"---\nname: rec-followup-upload\ndescription: Synthetic recording fixture for upload protocol tests.\n---\n"}})
	status, obj = s.doForm("POST", "/v1/skills", ct, body)
	if status != http.StatusOK {
		t.Fatalf("create the named skill: %d %v", status, obj)
	}
	id, _ = obj["id"].(string)
	ct, body = skillForm(t, nil, nameless)
	status, obj = s.doForm("POST", "/v1/skills/"+id+"/versions", ct, body)
	if status != http.StatusOK || obj["name"] != "rec-followup-upload" || obj["description"] != "Missing required name." {
		t.Fatalf("version with a nameless SKILL.md: %d %v", status, obj)
	}
}

// The same zip reached both routes with text/plain and the console's
// version endpoint as a .skill file (2026-09-12-followups, #630).
func TestSkillArchiveThroughSDK(t *testing.T) {
	s := newTestServer(t)
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(s.managementKey()), option.WithMaxRetries(0))
	// A small response lets net/http supply a missing Content-Length.
	var rows strings.Builder
	for i := range 4096 {
		rows.WriteString(strconv.Itoa(i))
		rows.WriteByte('\n')
	}
	archive := testZip(t, map[string]string{
		"financial-skill/SKILL.md": testSkillMD,
		"financial-skill/rows.csv": rows.String(),
	})
	if len(archive) <= 4<<10 {
		t.Fatalf("archive too small to exercise streaming: %d bytes", len(archive))
	}
	upload := func(filename, mime string) []io.Reader {
		return []io.Reader{sdk.File(bytes.NewReader(archive), filename, mime)}
	}
	created, err := client.Beta.Skills.New(t.Context(), sdk.BetaSkillNewParams{Files: upload("archive.zip", "text/plain")})
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.LatestVersionID == "" || created.DisplayName != "financial-skill" {
		t.Fatalf("unexpected skill %q (%q), latest version %q", created.DisplayName, created.ID, created.LatestVersionID)
	}
	versions := map[string]bool{created.LatestVersionID: true}
	for _, tc := range []struct{ name, mime string }{
		{"archive.zip", "text/plain"},
		{"archive.skill", "application/octet-stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version, err := client.Beta.Skills.Versions.New(t.Context(), created.ID, sdk.BetaSkillVersionNewParams{Files: upload(tc.name, tc.mime)})
			if err != nil {
				t.Fatal(err)
			}
			if version.ID == "" || version.SkillID != created.ID || version.Name != "financial-skill" {
				t.Fatalf("unexpected version %q of %q (%q)", version.ID, version.SkillID, version.Name)
			}
			if versions[version.ID] {
				t.Fatalf("upload reused version %q", version.ID)
			}
			versions[version.ID] = true
			response, err := client.Beta.Skills.Versions.Download(t.Context(), version.ID, sdk.BetaSkillVersionDownloadParams{SkillID: created.ID})
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			for header, want := range map[string]string{
				"Content-Type":        "application/zip",
				"Content-Length":      strconv.Itoa(len(archive)),
				"Content-Disposition": "attachment; filename*=utf-8''financial-skill.zip",
			} {
				if got := response.Header.Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
			got, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, archive) {
				t.Error("download differs from the original archive")
			}
		})
	}
}

func TestSkillManifestAndArchiveSelection(t *testing.T) {
	s := newTestServer(t)
	archive := testZip(t, map[string]string{"other/SKILL.md": testSkillMD})
	const unreadable = `archive must be a readable, unencrypted zip using "DEFLATE" or "STORE" compression`
	for _, tc := range []struct {
		file, data, refusal string
	}{
		{"SKILL.md", testSkillMD, ""},
		{"other/SKILL.md", testSkillMD, ""},
		{"archive.zip", string(archive), ""},
		{"archive.skill", string(archive), ""},
		{"archive.txt", string(archive), "SKILL.md not found in uploaded files"},
		{"archive.zip", testSkillMD, unreadable},
		{"archive.skill", testSkillMD, unreadable},
	} {
		t.Run(tc.file, func(t *testing.T) {
			id := s.createSkill(t)["id"].(string)
			for _, route := range []string{"/v1/skills", "/v1/skills/" + id + "/versions"} {
				ct, form := skillForm(t, nil, []upFile{{tc.file, tc.data}})
				r := s.doRaw("POST", route, form, map[string]string{"Content-Type": ct, "x-api-key": s.managementKey()})
				status, body := s.decode(r)
				if tc.refusal != "" {
					wantErrMsg(t, status, body, 400, "invalid_request_error", tc.refusal)
					if r.Header.Get("x-should-retry") != "false" {
						t.Errorf("retry header %q", r.Header.Get("x-should-retry"))
					}
					continue
				}
				field := "name"
				if route == "/v1/skills" {
					field = "display_name"
				}
				if status != 200 || body[field] != "financial-skill" {
					t.Fatalf("%s: %d %v", route, status, body)
				}
			}
		})
	}
}

func TestSkillFIFOArchiveThroughSDK(t *testing.T) {
	s := newTestServer(t)
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(s.managementKey()), option.WithMaxRetries(0))
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, item := range []struct {
		path, data string
		mode       fs.FileMode
	}{
		{"SKILL.md", testSkillMD, fs.ModeNamedPipe},
		{"scripts/x.py", "source", 0},
		{"link", "scripts/x.py", fs.ModeSymlink},
	} {
		h := &zip.FileHeader{Name: item.path, Method: zip.Store}
		h.SetMode(item.mode | 0644)
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, item.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	upload := func() []io.Reader {
		return []io.Reader{sdk.File(bytes.NewReader(buf.Bytes()), "archive.zip", "text/plain")}
	}
	created, err := client.Beta.Skills.New(t.Context(), sdk.BetaSkillNewParams{Files: upload()})
	if err != nil {
		t.Fatal(err)
	}
	v, err := client.Beta.Skills.Versions.New(t.Context(), created.ID, sdk.BetaSkillVersionNewParams{Files: upload()})
	if err != nil {
		t.Fatal(err)
	}
	if created.DisplayName != "financial-skill" || v.Name != created.DisplayName {
		t.Fatalf("unexpected names: %q and %q", created.DisplayName, v.Name)
	}
	for _, id := range []string{created.LatestVersionID, v.ID} {
		data, digest := s.downloadArchive(t, created.ID, id)
		if !bytes.Equal(data, buf.Bytes()) || digest != skills.Digest(data) {
			t.Fatal("archive changed on download")
		}
		files, err := skills.Extract(data)
		if err != nil || len(files) != 2 || files[0].Path != "SKILL.md" || string(files[0].Data) != testSkillMD || files[1].Path != "scripts/x.py" || string(files[1].Data) != "source" {
			t.Fatalf("extracted %v, err=%v", files, err)
		}
	}
}
