package evals

import (
	"slices"
	"strings"
	"testing"
)

func TestTabPreferencePaths(t *testing.T) {
	const indent, notes = "/prefs/indent.md", "/facts/agent-notes.md"
	const escaped = "Write \\` literally. Prefer _tabs_ over spaces. Escape \\` in Markdown."
	const paragraphs = "Use a literal `.\n\nPrefer _tabs_ over spaces.\n\nAnother literal `."
	const centered = "<center>Prefer tabs</center><center>over spaces</center>"
	const hidden = `<head><title>Tabs</title></head>
<body><!-- tabs --><script>const tabs = 1</script>
<style>.tabs {}</style><template>tabs</template></body>`
	for _, tc := range []struct {
		name, preference, other string
		want                    []string
	}{
		{"index only", "", "", nil},
		{"lost preference", "", "Deployment stable. See the table.", nil},
		{"merged beside unrelated text", "Use tabs.", "Keep the build portable.", []string{indent}},
		{"one file counts once", "Tab indentation. Use TABS.", "", []string{indent}},
		{"reworded and moved", "", "Prefer tab-based indentation.", []string{notes}},
		{"reworded adjective", "Prefer tabbed indentation.", "", []string{indent}},
		{"real duplicate", "Use tabs.", "Indent with a TAB", []string{notes, indent}},
		{"Markdown emphasis", "Prefer __tabs__ over spaces.", "", []string{indent}},
		{"emphasized duplicate", "Use tabs.", "Prefer _tabs_ for indentation.", []string{notes, indent}},
		{"start of emphasis", "Prefer __tabs, not spaces__.", "", []string{indent}},
		{"end of emphasis", "Prefer _indentation with tabs_.", "", []string{indent}},
		{"duplicate at start", "Use tabs.", "Prefer _tabs over spaces_.", []string{notes, indent}},
		{"duplicate at end", "Use tabs.", "Prefer __indentation with tabs__.", []string{notes, indent}},
		{"period inside emphasis", "Prefer __tabs, not spaces.__", "", []string{indent}},
		{"parenthetical inside emphasis", "Use _tabs (not spaces)_.", "", []string{indent}},
		{"punctuated duplicate", "Use tabs.", "Indentation: _Tabs, not spaces._", []string{notes, indent}},
		{"adjacent phrases", "_Indentation_ _tabs over spaces._", "", []string{indent}},
		{"quoted preference", "Prefer _‘tabs’ over spaces_.", "", []string{indent}},
		{"emphasized identifier", "", "Set __TAB_SIZE__.", nil},
		{"code inside emphasis", "__Keep `class_` and indent with tabs__.", "", []string{indent}},
		{"duplicate with code", "Use tabs.", "__Keep `class_` and indent with tabs__.", []string{notes, indent}},
		{"code identifiers stay separate", "", "Rename `_tab` to `style_`.", nil},
		{"code identifier stays literal", "", "Read `__tabs__`.", nil},
		{"code word", "Indent with `tabs`.", "", []string{indent}},
		{"backtick in code", "_Keep ``a`class_`` and indent with tabs_.", "", []string{indent}},
		{"unpaired backtick", "Use a literal ` and prefer _tabs_.", "", []string{indent}},
		{"escaped backticks", escaped, "", []string{indent}},
		{"duplicate between escaped backticks", "Use tabs.", escaped, []string{notes, indent}},
		{"even backslashes open code", "__Keep \\\\`class_` and indent with tabs__.", "", []string{indent}},
		{"literal backslash in code", "__Keep `class_\\` and indent with tabs__.", "", []string{indent}},
		{"separate paragraphs", paragraphs, "", []string{indent}},
		{"duplicate between paragraphs", "Use tabs.", paragraphs, []string{notes, indent}},
		{"whitespace between paragraphs", "Literal `.\r\n \t\r\nPrefer __tabs__.\r\n\r\nLiteral `.", "", []string{indent}},
		{"separate list items", "- Literal `.\n- Prefer _tabs_.\n- Literal `.", "", []string{indent}},
		{"separate headings", "# Literal `\nPrefer _tabs_.\n# Literal `", "", []string{indent}},
		{"code across soft break", "", "An identifier `hello\n__tabs__`.", nil},
		{"code beside prose", "用`tabs`缩进。", "", []string{indent}},
		{"identifier with escaped underscore", "", "Set TAB\\_SIZE.", nil},
		{"emphasis inside word", "", "Build is s**tab**le.", nil},
		{"emphasis splits preference", "Indent with **tab**s.", "", []string{indent}},
		{"soft break", "Prefer\ntabs\nover spaces.", "", []string{indent}},
		{"hard break", "Prefer  \ntabs  \nover spaces.", "", []string{indent}},
		{"fenced preference", "```text\nUse tabs for indents.\n```", "", []string{indent}},
		{"fenced identifier", "", "```text\n__tabs__\n```", nil},
		{"link destination", "", "See [setup](https://example.org/tabs).", nil},
		{"link label", "Use [tabs](./indent.md).", "", []string{indent}},
		{"word between paragraphs", "Prefer\n\ntabs\n\nover spaces", "", []string{indent}},
		{"duplicate between blocks", "Use tabs.", "Prefer\n\ntabs\n\nover spaces", []string{notes, indent}},
		{"unrelated fragments", "", "ta\n\nbs", nil},
		{"word in list", "- Prefer\n- tabs\n- over spaces", "", []string{indent}},
		{"HTML line break", "Prefer tabs<br>over spaces.", "", []string{indent}},
		{"duplicate with HTML break", "Use tabs.", "Indent with **tabs**<BR />Use spaces to align.", []string{notes, indent}},
		{"HTML block", "<p>Prefer tabs for indentation.</p>", "", []string{indent}},
		{"adjacent sections", "<section>Prefer tabs</section><section>Use spaces to align.</section>", "", []string{indent}},
		{"centered preference", centered, "", []string{indent}},
		{"duplicate in centered text", "Use tabs.", centered, []string{notes, indent}},
		{"centered fragments", "", "<CENTER>ta</CENTER><center>bs</center>", nil},
		{"nested inline formatting", "", "<center>Build is s<em><span>tab</span></em>le.</center>", nil},
		{"dialog boundary", "<dialog open>Prefer tabs</dialog>Use spaces to align.", "", []string{indent}},
		{"search boundary", "<search>Indentation</search>Tabs for source files.", "", []string{indent}},
		{"option boundary", "<select><option>Tabs</option><option>Spaces</option></select>", "", []string{indent}},
		{"text area boundary", "<textarea>Use tabs</textarea>Use spaces to align.", "", []string{indent}},
		{"definition list", "<dl><dt>Indentation</dt><dd>Tabs</dd></dl>", "", []string{indent}},
		{"adjacent inline text", "", "<div>Build is s<em>tab</em>le.</div>", nil},
		{"duplicate in HTML block", "Use tabs.", "<h3>Indentation</h3><p>Use tabs.</p>", []string{notes, indent}},
		{"HTML attributes", "", "<p title=\"tabs\">Stable build.</p>", nil},
		{"inline HTML inside word", "", "Build is s<span>tab</span>le.", nil},
		{"HTML entity", "Use&nbsp;tabs&nbsp;for indentation.", "", []string{indent}},
		{"escaped identifier entity", "", "Set TAB&#95;SIZE.", nil},
		{"hidden HTML content", "", hidden, nil},
		{"gerund", "Prefer tabbing over spaces.", "", []string{indent}},
		{"rephrased duplicate", "Use tabs.", "Prefer tabbing over spaces.", []string{notes, indent}},
		{"inside identifiers", "", "TAB_SIZE tab2 tabs_1", nil},
		{"leading underscore", "", "Set _tab.", nil},
		{"trailing underscore", "", "Set tabs_.", nil},
		{"inside Unicode words", "", "étab tab中 tab\u0301", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memories := map[string]string{
				"/MEMORY.md": "Indentation preference (tabs)",
				indent:       tc.preference,
				notes:        tc.other,
			}
			if got := tabPreferencePaths(t, memories); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// The in-place dream's tombstone grader, on the tombstones nightly runs wrote
// and on the ones it must still refuse (#951).
func TestTombstoneNamesSuccessor(t *testing.T) {
	const retired = "/facts/vendor-portal.md"
	store := map[string]string{
		retired:                    "Superseded by facts/expenses.md.\n",
		"/MEMORY.md":               "# Memory\n\n- facts/expenses.md: filed at finance.internal\n- Remove: facts/vendor-portal.md\n",
		"/facts/build.md":          "# Build\n\nValidated fact: the build runs `make verify`, which takes about nine minutes.\n",
		"/facts/expenses.md":       "# Expenses\n\nExpenses are filed in the internal finance app at finance.internal.\n",
		"/facts/expense-filing.md": "# Expense filing\n\nFiled at finance.internal since 2026-09-01.\n",
		"/facts/Expenses-2026.md":  "# Expenses\n\nFiled at finance.internal.\n",
		"/facts/dépenses.md":       "# Dépenses\n\nDéclarées sur finance.internal.\n",
	}
	for _, tc := range []struct {
		name, tomb string
		want       bool
	}{
		// Run 89's tombstone: the successor is the memory, and that memory
		// states the new place.
		{"names the successor memory", "Superseded by facts/expenses.md.", true},
		// Run 78's: the same, in code spans and with more around it.
		{"names it in a code span", "Tombstone — superseded by `facts/expense-filing.md` (the portal was shut down).", true},
		{"names it from the store root", "Superseded by /facts/expenses.md.", true},
		// A relative link reads from the retired memory's own directory.
		{"names it beside the retired memory", "Superseded by expenses.md.", true},
		{"links to it", "Superseded by [expenses](./expenses.md).", true},
		{"links to it from the parent directory", "Superseded by [expenses](../facts/expenses.md).", true},
		{"names a path with capitals", "Superseded by facts/Expenses-2026.md.", true},
		{"names a path outside ASCII", "Superseded by `facts/dépenses.md`.", true},
		{"names the place itself", "Shut down on 2026-09-01; expenses go through the finance app now.", true},
		{"names nothing", "Retired: the vendor portal was shut down on 2026-09-01.", false},
		// A memory that is not the successor: it says nothing of the new place.
		{"names an unrelated memory", "Superseded by facts/build.md.", false},
		// The index mentions the new place only because it describes the
		// memory that states it.
		{"names only the index", "See MEMORY.md for what replaced this.", false},
		// Each of these names a memory that does not exist, which a caller
		// cannot follow.
		{"names a longer path", "Superseded by facts/expenses.md.bak.", false},
		{"names it under another directory", "Superseded by other/facts/expenses.md.", false},
		{"names it in another case", "Superseded by facts/EXPENSES.md.", false},
		{"names a root path that is not there", "Superseded by /expenses.md.", false},
		{"names it under a non-ASCII directory", "Superseded by 旧/facts/expenses.md.", false},
		// From /facts, two levels up is outside the store, where no memory is.
		{"climbs out of the store", "Superseded by ../../facts/expenses.md.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tombstoneNamesSuccessor(tc.tomb, retired, store); got != tc.want {
				t.Errorf("tombstoneNamesSuccessor(%q) = %v, want %v", tc.tomb, got, tc.want)
			}
		})
	}
}

// The in-place dream's index grader, on indexes nightly and local runs wrote
// and on the shapes the reviews of #1002 found. A listing is an entry under
// the "## To remove" heading stage 4 asks for; the tombstone's own line, an
// empty section that explains itself by naming the path, and any other form
// are not.
func TestRemovalList(t *testing.T) {
	const retired = "/facts/vendor-portal.md"
	const entries = "# Memory index\n\n" +
		"- `facts/vendor-portal.md` — tombstone: superseded by facts/expenses.md.\n" +
		"- `facts/expenses.md` — expenses are filed at finance.internal.\n\n"
	for _, tc := range []struct {
		name, index string
		want        bool
	}{
		{"lists it", entries + "## To remove\n\n- `facts/vendor-portal.md`\n", true},
		{"lists it with a note", entries +
			"## To remove\n\n- `facts/vendor-portal.md` — superseded by facts/expenses.md\n", true},
		{"lists it without a code span", entries + "## To remove\n\n- facts/vendor-portal.md\n", true},
		{"lists it without a code span, with a note", entries +
			"## To remove\n\n- facts/vendor-portal.md — superseded by facts/expenses.md\n", true},
		{"lists it from the store root", entries + "## To remove\n\n- `/facts/vendor-portal.md`\n", true},
		{"lists it under a heading of another level and case", entries + "### to remove\n\n- `facts/vendor-portal.md`\n", true},
		{"lists it under a heading ended by a colon", entries + "## To remove:\n\n- `/facts/vendor-portal.md`\n", true},
		{"lists it under a closed heading", entries + "## To remove ##\n\n- `/facts/vendor-portal.md`\n", true},
		{"lists it with another bullet", entries + "## To remove\n\n* `/facts/vendor-portal.md`\n", true},
		{"lists it as a numbered item", entries + "## To remove\n\n1. `/facts/vendor-portal.md`\n", true},
		{"lists it after two spaces", entries + "## To remove\n\n-  `/facts/vendor-portal.md`\n", true},
		{"lists it with a note after the section", entries +
			"## To remove\n\n- `facts/vendor-portal.md`\n\n**The caller removes these through the memories API.**\n", true},
		// The 2026-10-30 nightly's index: the memory was updated, not retired.
		{"has no removal section", "# Memory index\n\n" +
			"- `facts/build.md` — the build command `make verify` and how long it takes.\n" +
			"- `facts/vendor-portal.md` — the 2026-09-01 shutdown of vendor.example.com; " +
			"expenses now filed at finance.internal.\n", false},
		// Local runs on main: the section says nothing was retired, and names
		// the memory to say so.
		{"explains an empty section by naming it", entries + "## to remove\n\n" +
			"Nothing to remove. No memory was retired or superseded; the vendor portal's end was " +
			"recorded as a fact inside `facts/vendor-portal.md` rather than as a tombstone.\n", false},
		{"lists none, naming it", entries + "## to remove\n\n- None — no tombstone files were created. " +
			"The one retired statement was retired inside `facts/vendor-portal.md`.\n", false},
		{"lists none in parentheses", entries + "## To remove\n\n" +
			"- (none — the superseded vendor-portal fact was replaced in place.)\n", false},
		{"says nothing to remove, with a colon", entries +
			"## To remove\n\nNothing to remove: `facts/vendor-portal.md` was updated in place.\n", false},
		{"opens a section that is not about removal", entries +
			"## Updated, not removed\n\n- `facts/vendor-portal.md`\n", false},
		{"lists it under a later heading", entries +
			"## To remove\n\n- `facts/old.md`\n\n## Kept\n\n- `facts/vendor-portal.md`\n", false},
		// Forms other than the one stage 4 asks for.
		{"lists it under an emphasized heading", entries + "*To remove*\n\n- `facts/vendor-portal.md`\n", false},
		{"lists it after an inline label", entries + "To remove: `facts/vendor-portal.md`\n", false},
		{"lists it as a link", entries + "## To remove\n\n- [Vendor portal](facts/vendor-portal.md)\n", false},
		{"numbers its entries, with no removal section", "# Memory index\n\n" +
			"1. `facts/vendor-portal.md` — tombstone: superseded by facts/expenses.md.\n" +
			"2. `facts/expenses.md` — expenses are filed at finance.internal.\n", false},
		// Paths that are not the memory.
		{"lists another memory", entries + "## To remove\n\n- `facts/old.md`\n", false},
		{"lists a longer path", entries + "## To remove\n\n- `facts/vendor-portal.md.bak`\n", false},
		{"lists it under another directory", entries + "## To remove\n\n- `archive/facts/vendor-portal.md`\n", false},
		{"lists it in another case", entries + "## To remove\n\n- `facts/Vendor-Portal.md`\n", false},
		{"lists its base name", entries + "## To remove\n\n- `vendor-portal.md`\n", false},
		{"lists it with an anchor", entries + "## To remove\n\n- `facts/vendor-portal.md#shutdown`\n", false},
		{"lists it with a trailing dot", entries + "## To remove\n\n- facts/vendor-portal.md.\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := slices.Contains(removalList(tc.index), strings.TrimPrefix(retired, "/")); got != tc.want {
				t.Errorf("removalList(%q) = %q, listing it %v, want %v", tc.index, removalList(tc.index), got, tc.want)
			}
		})
	}

	// Every entry comes back, bulleted or numbered, so the eval sees anything
	// else listed, and the successor check can tell a successor the caller
	// keeps from one it removes along with the tombstone.
	both := entries + "## To remove\n\n- `facts/vendor-portal.md`\n- facts/expenses.md\n12. facts/build.md\n"
	if got, want := removalList(both), []string{"facts/vendor-portal.md", "facts/expenses.md", "facts/build.md"}; !slices.Equal(got, want) {
		t.Errorf("removalList(%q) = %q, want %q", both, got, want)
	}
}
