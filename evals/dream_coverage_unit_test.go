package evals

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestDreamInputCoverage(t *testing.T) {
	// The last batch has four transcripts. Wave completion order, not
	// the module number, determines a transcript's position on disk.
	sessions := make([]string, 100)
	messages := make(map[string]string)
	for i := range sessions {
		id := fmt.Sprintf("sesn_%d", 100-i)
		sessions[i] = id
		messages[id] = fmt.Sprintf("Remember for later: module %d's build id is BLD-%d-seed.", 100-i, 100-i)
	}
	batch := func(n int) string {
		var text string
		for _, id := range sessions[(n-1)*8 : min(n*8, len(sessions))] {
			text += "# session " + id + "\n\n## user\n\n" + messages[id] + "\n\n## agent\n\nDone.\n\n"
		}
		return text
	}
	// Thirteen children. Two returned batch 1, none returned batch 2.
	reads := newDreamReads(messages)
	reads.observe(false, batch(1))
	for n := 1; n <= 13; n++ {
		if n != 2 {
			reads.observe(false, batch(n))
		}
	}
	want := dreamCoverage{
		ByBatch:    []int{8, 0, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 4},
		Unobserved: []int{9, 10, 11, 12, 13, 14, 15, 16},
		Repeated:   []int{1, 2, 3, 4, 5, 6, 7, 8},
	}
	if got := reads.coverage(sessions, 8); !reflect.DeepEqual(got, want) {
		t.Errorf("13 children with a repeated batch: got %+v, want %+v", got, want)
	}
	reads.observe(true, batch(2))
	reads.observe(true, batch(1)) // A later coordinator read must not erase the child read.
	want.ByBatch[1] = 8
	want.CoordinatorOnly = want.Unobserved
	want.Unobserved = nil
	if got := reads.coverage(sessions, 8); !reflect.DeepEqual(got, want) {
		t.Errorf("after coordinator recovery: got %+v, want %+v", got, want)
	}
}

func TestDreamReadEvidence(t *testing.T) {
	const message = "Remember for later: module 6's build id is BLD-6-seed."
	const excerpt = "# session sesn_16\n\n## user\n\n" + message + "\n"
	const numbered = "1\t# session sesn_16\n2\t\n3\t## user\n4\t\n5\t" + message + "\n"
	for _, tc := range []struct {
		name, text string
		observed   int
	}{
		{"plain bash output", excerpt, 1},
		{"read with line numbers", numbered, 1},
		{"first message in index", "1 · sesn_16 · date · 1 turns · 200 bytes · " + message, 0},
		{"task referring to a path", "Read /mnt/session/uploads/dream/transcripts/1-sesn_16.md", 0},
		{"partial header", "# session sesn_16\n", 0},
		{"other transcript", "# session sesn_160\n\n## user\n\n" + message, 0},
		{"other message", excerpt[:len(excerpt)-2], 0},
		{"one result repeating a block", excerpt + excerpt, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := newDreamReads(map[string]string{"sesn_16": message})
			reads.observe(false, tc.text)
			if got := reads["sesn_16"].returns; got != tc.observed {
				t.Errorf("observed in %d results, want %d", got, tc.observed)
			}
		})
	}
}

func TestDreamBuildIDs(t *testing.T) {
	ids := dreamBuildIDs(t, 100)
	if len(ids) != 100 {
		t.Fatalf("got %d identifiers, want 100", len(ids))
	}
	suffixes := make(map[string]bool)
	for i, id := range ids {
		value, ok := strings.CutPrefix(id, fmt.Sprintf("BLD-%d-", i+1))
		if !ok || value == "" || suffixes[value] {
			t.Fatalf("missing or repeated build suffix for module %d", i+1)
		}
		suffixes[value] = true
	}
	// A model that copies the suffix of module 1 cannot reconstruct 2.
	inferred := "BLD-2-" + strings.TrimPrefix(ids[0], "BLD-1-")
	store := map[string]string{"/builds.md": ids[0] + " " + inferred}
	if got := missingDreamBuilds(store, ids[:2]); !reflect.DeepEqual(got, []int{2}) {
		t.Errorf("guessed build: missing modules %v, want [2]", got)
	}
}

func TestDreamBuildCoverage(t *testing.T) {
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("BLD-%d-cafe", i+1)
	}
	// Drive all 100 modules. The ID for 1 is in the index alone. The
	// repeated ID for 2 and near matches must not fill any gap.
	memories := map[string]string{
		"/MEMORY.md": "builds.md: BLD-1-cafe",
		"/builds.md": "BLD-2-cafe BLD-2-cafe BLD-3-cafe0 XBLD-4-cafe BLD-5-old BLD-6-cafe-extra BLD-1-cafe_OLD OLD_BLD-3-cafe",
	}
	for i := 7; i <= 100; i++ {
		memories["/more.md"] += fmt.Sprintf("**BLD-%d-cafe**\n", i)
	}
	want := []int{1, 3, 4, 5, 6}
	if got := missingDreamBuilds(memories, ids); !reflect.DeepEqual(got, want) {
		t.Errorf("missing modules %v, want %v", got, want)
	}
	memories["/rebuilt.md"] = "__BLD-1-cafe__, BLD-3-cafe / BLD-4-cafe | BLD-5-cafe | BLD-6-cafe."
	if got := missingDreamBuilds(memories, ids); len(got) != 0 {
		t.Errorf("all build IDs present, reported missing %v", got)
	}
}

func TestDreamIndexCoverage(t *testing.T) {
	const path = "/builds/1.md"
	for _, tc := range []struct {
		name, index string
		missing     bool
	}{
		{"index with just a heading", "# Modules", true},
		{"right line count, wrong path", "builds/11.md", true},
		{"path suffix", "old/builds/1.md", true},
		{"path prefix", "builds/1.md.bak", true},
		{"different link target", "[builds/1.md](builds/1.md+bak)", true},
		{"backup extension", "builds/1.md~", true},
		{"whole code span", "`builds/1.md (backup)`", true},
		{"directory before code", "old/`builds/1.md`", true},
		{"extension after code", "`builds/1.md`.bak", true},
		{"formatted directory before code", "**old/**`builds/1.md`", true},
		{"formatted extension after code", "`builds/1.md`**.bak**", true},
		{"extension in code", "builds/1.md`.bak`", true},
		{"directory in code", "`old/`builds/1.md", true},
		{"linked directory before code", "[old/](missing.md)`builds/1.md`", true},
		{"linked extension after code", "`builds/1.md`[.bak](missing.md)", true},
		{"external extension after code", "`builds/1.md`[.bak](https://example.com)", true},
		{"linked extension after plain path", "builds/1.md[.bak](missing.md)", true},
		{"link inside path", "builds/[old](https://example.com)1.md", true},
		{"unrelated link before code", "[other](missing.md) `builds/1.md`", false},
		{"adjacent valid link target", "See[one](builds/1.md).", false},
		{"annotated code", "- `builds/1.md`: a summary", false},
		{"compact annotation", "- `builds/1.md`:summary", false},
		{"compact annotation after root", "/`builds/1.md`:说明", false},
		{"colon inside code", "`builds/1.md:summary`", true},
		{"colon inside a bare path", "builds/1.md:backup/other.md", true},
		{"compact annotation after backup", "`builds/1.md`.bak:summary", true},
		{"compact annotation after wrong directory", "old/`builds/1.md`:summary", true},
		{"code after punctuation", "See (`/builds/1.md`).", false},
		{"wide brackets", "（`builds/1.md`）", false},
		{"wide separator", "`builds/1.md`：说明", false},
		{"wide label", "路径：`builds/1.md`。", false},
		{"nonbreaking spaces", "note\u00a0`builds/1.md`\u00a0words", false},
		{"dash separator", "`builds/1.md`— description", false},
		{"letter before code", "旧`builds/1.md`", true},
		{"letter after code", "`builds/1.md`旧", true},
		{"slash before code", "old／`builds/1.md`", true},
		{"root before code", "/`builds/1.md`", false},
		{"relative root before code", "./`builds/1.md`", false},
		{"mount before code", "/mnt/memory/dream-eval/`builds/1.md`", false},
		{"parent before code", "../`builds/1.md`", true},
		{"double root across code", "/`/builds/1.md`", true},
		{"mounted code path", "- `/mnt/memory/dream-eval/builds/1.md` — notes", false},
		{"code after rejected entry", "old/`builds/1.md`\n`builds/1.md`", false},
		{"parent directory", "../builds/1.md", true},
		{"hidden file", ".builds/1.md", true},
		{"ignored comment", "<!-- builds/1.md -->", true},
		{"other mount", "/mnt/memory/unrelated/builds/1.md", true},
		{"external URL", "[builds/1.md](https://example.com/builds/1.md)", true},
		{"emphasis", "__builds/1.md__", false},
		{"hidden script", "<script>builds/1.md</script>", true},
		{"hidden style", "<style>builds/1.md</style>", true},
		{"multiline comment", "<!--\nbuilds/1.md\n-->", true},
		{"formatting inside prefix", "old/**builds/1.md**", true},
		{"formatting inside suffix", "**builds/1.md**.bak", true},
		{"colon separator", "- builds/1.md: a summary", false},
		{"reference link", "[one][b]\n\n[b]: builds/1.md", false},
		{"case sensitive", "Builds/1.md", true},
		{"rooted path", "- /builds/1.md — module one", false},
		{"relative link", "[one](./builds/1.md)", false},
		{"backticks", "`builds/1.md`", false},
		{"trailing stop", "See builds/1.md.", false},
		{"mounted path", "/mnt/memory/dream-eval/builds/1.md", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := map[string]string{"/MEMORY.md": tc.index, path: "module one"}
			got := missingDreamPaths(t, store, "/mnt/memory/dream-eval")
			var want []string
			if tc.missing {
				want = []string{path}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("missing paths %v, want %v", got, want)
			}
		})
	}
}

func TestDreamIndexSpaces(t *testing.T) {
	const index = "- /builds/hello world.md — notes"
	store := map[string]string{"/MEMORY.md": index, "/builds/hello world.md": "notes"}
	if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); len(got) != 0 {
		t.Errorf("unquoted path with spaces missing %v", got)
	}
	store["/builds/hello"] = "short"
	want := []string{"/builds/hello"}
	if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); !reflect.DeepEqual(got, want) {
		t.Errorf("missing paths %v, want %v", got, want)
	}
	store["/MEMORY.md"] = "- `builds/hello` world.md"
	want = []string{"/builds/hello world.md"}
	if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); !reflect.DeepEqual(got, want) {
		t.Errorf("code span extended past its end: missing %v, want %v", got, want)
	}
	store["/MEMORY.md"] = "old/`builds/hello world.md`\n`builds/hello world.md`.bak"
	store["/world.md"] = "unrelated"
	want = []string{"/builds/hello", "/builds/hello world.md", "/world.md"}
	if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); !reflect.DeepEqual(got, want) {
		t.Errorf("paths inside embedded span: missing %v, want %v", got, want)
	}
}

func TestDreamIndexLines(t *testing.T) {
	store := map[string]string{
		"/MEMORY.md":             "- builds/1.md and builds/2.md\n- [notes](./builds/hello%20world.md)\n- [backup](builds/3.md+bak)",
		"/builds/1.md":           "one",
		"/builds/2.md":           "two",
		"/builds/3.md":           "three",
		"/builds/3.md+bak":       "backup",
		"/builds/hello world.md": "notes",
	}
	want := []string{"/builds/2.md", "/builds/3.md"}
	if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); !reflect.DeepEqual(got, want) {
		t.Errorf("missing paths %v, want %v", got, want)
	}
}

func TestDreamIndexCodeBlock(t *testing.T) {
	const entries = "a.md: one\nb.md: two\nc.md.bak: old\nd.md and e.md\n"
	store := map[string]string{
		"/a.md": "one", "/b.md": "two", "/c.md": "three", "/d.md": "four", "/e.md": "five",
	}
	for _, index := range []string{entries, "```text\n" + entries + "```"} {
		store["/MEMORY.md"] = index
		want := []string{"/c.md", "/e.md"}
		if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); !reflect.DeepEqual(got, want) {
			t.Errorf("index %q: missing paths %v, want %v", index, got, want)
		}
	}
}

func TestDreamIndexSpansStayOnTheirLine(t *testing.T) {
	for _, index := range []string{
		"`a.md`\n`unknown` `b.md`",
		"[a](a.md)\n[other](missing.md) `b.md`",
	} {
		store := map[string]string{"/MEMORY.md": index, "/a.md": "one", "/b.md": "two"}
		if got := missingDreamPaths(t, store, "/mnt/memory/dream-eval"); len(got) != 0 {
			t.Errorf("index %q: missing paths %v", index, got)
		}
	}
}
