package evals

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/net/html"
)

type dreamRead struct {
	message string
	returns int
	child   bool
}

type dreamReads map[string]*dreamRead

func newDreamReads(messages map[string]string) dreamReads {
	reads := make(dreamReads, len(messages))
	for id, message := range messages {
		reads[id] = &dreamRead{message: message}
	}
	return reads
}

// RenderDream opens with the session heading and the seeded user turn.
// read adds line numbers, bash can return several files verbatim. INDEX.md
// contains the same first messages, so a build ID alone proves too little.
var transcriptStart = regexp.MustCompile(`(?m)^(?:1\t)?# session (\S+)\n(?:2\t)?\n(?:3\t)?## user\n(?:4\t)?\n(?:5\t)?([^\n]+)$`)

func (reads dreamReads) observe(primary bool, text string) {
	counted := make(map[string]bool)
	for _, match := range transcriptStart.FindAllStringSubmatch(text, -1) {
		if seen := reads[match[1]]; seen != nil && seen.message == match[2] && !counted[match[1]] {
			counted[match[1]] = true
			seen.returns++
			seen.child = seen.child || !primary
		}
	}
}

type dreamCoverage struct {
	ByBatch, Unobserved, Repeated, CoordinatorOnly []int
}

func (reads dreamReads) coverage(sessions []string, batch int) dreamCoverage {
	var c dreamCoverage
	for i, id := range sessions {
		if i%batch == 0 {
			c.ByBatch = append(c.ByBatch, 0)
		}
		seen := reads[id]
		if seen == nil || seen.returns == 0 {
			c.Unobserved = append(c.Unobserved, i+1)
			continue
		}
		c.ByBatch[i/batch]++
		if seen.returns > 1 {
			c.Repeated = append(c.Repeated, i+1)
		}
		if !seen.child {
			c.CoordinatorOnly = append(c.CoordinatorOnly, i+1)
		}
	}
	return c
}

// Follow the successful cloud tool results, not task descriptions, agent
// reports or the stage 1 manifest. The coordinator may rebuild a digest
// in stage 2 or later. Limit the query to the executor's single text block.
func (s *stack) observeDreamReads(ctx context.Context, id string, reads dreamReads) error {
	rows, err := s.pool.Query(ctx, `
        SELECT r.thread_id IS NULL, r.payload->'content'->0->>'text'
          FROM events r
          JOIN events u ON u.session_id = r.session_id AND u.id = r.payload->>'tool_use_id'
                       AND u.thread_id IS NOT DISTINCT FROM r.thread_id AND u.seq < r.seq
         WHERE r.session_id = $1 AND r.type = 'agent.tool_result'
           AND r.payload->'is_error' = 'false'::jsonb
           AND r.payload->'content'->0->>'type' = 'text'
           AND u.type = 'agent.tool_use' AND u.payload->>'name' IN ('read', 'bash')
           AND u.seq > (SELECT seq FROM events
                         WHERE session_id = $1 AND type = 'user.message' AND thread_id IS NULL
                         ORDER BY seq OFFSET 1 LIMIT 1)`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var primary bool
		var text string
		if err := rows.Scan(&primary, &text); err != nil {
			return err
		}
		reads.observe(primary, text)
	}
	return rows.Err()
}

// Independent suffixes prevent one ID from predicting the other 99. In a
// live run the model also extracted a shared suffix as a "Build run token:"
// field, which the normal credential scan correctly rejects.
func dreamBuildIDs(t *testing.T, count int) []string {
	t.Helper()
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("BLD-%d-%s", i+1, newNonce(t))
	}
	return ids
}

// The steering asks for each literal build ID. An index entry is a
// pointer to the memory and cannot supply a missing fact.
func missingDreamBuilds(memories map[string]string, ids []string) []int {
	seen := make(map[string]bool)
	for name, text := range memories {
		if name == "/MEMORY.md" {
			continue
		}
		for _, word := range strings.FieldsFunc(text, func(r rune) bool {
			return r != '-' && r != '_' && !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
		}) {
			// Markdown emphasis may enclose a literal ID.
			for strings.HasPrefix(word, "_") && strings.HasSuffix(word, "_") && len(word) >= 2 {
				word = word[1 : len(word)-1]
			}
			if strings.HasPrefix(word, "BLD-") {
				seen[word] = true
			}
		}
	}
	var missing []int
	for i, id := range ids {
		if !seen[id] {
			missing = append(missing, i+1)
		}
	}
	return missing
}

// Read the mount from the session. A renamed store can have a new slug.
func (s *stack) dreamMount(t *testing.T, session, store string) string {
	t.Helper()
	resources, _ := s.getSession(t, session)["resources"].([]any)
	for _, item := range resources {
		r, _ := item.(map[string]any)
		mount, _ := r["mount_path"].(string)
		if r["type"] == "memory_store" && r["memory_store_id"] == store && mount != "" {
			return mount
		}
	}
	t.Fatalf("no mount for output store %s on session %s", store, session)
	return ""
}

// A path can be relative to the store, rooted, or use its actual mount.
func dreamRelativePath(s, mount string) string {
	if rel, ok := strings.CutPrefix(s, mount+"/"); ok {
		return rel
	}
	if rel, ok := strings.CutPrefix(s, "./"); ok {
		return rel
	}
	return strings.TrimPrefix(s, "/")
}

// A bare filename may contain spaces. At each word boundary prefer the
// longest whole path so "hello world.md" cannot stand in for "hello".
func firstDreamPath(line, mount string, paths []string) string {
	for i := range line {
		if i > 0 && !strings.ContainsRune(" \t([{|", rune(line[i-1])) {
			continue
		}
		text := dreamRelativePath(line[i:], mount)
		var best string
		for _, name := range paths {
			if name == "/MEMORY.md" || len(name) <= len(best) {
				continue
			}
			tail, ok := strings.CutPrefix(text, name[1:])
			if ok && (tail == "" || strings.ContainsRune(" \t)]}|", rune(tail[0])) ||
				strings.ContainsRune(".,:;", rune(tail[0])) && (len(tail) == 1 || tail[1] == ' ' || tail[1] == '\t')) {
				best = name
			}
		}
		if best != "" {
			return best
		}
	}
	return ""
}

// Stage 4 asks for one line per memory. Parse the whole index so reference
// links resolve and multiline comments disappear. Accumulate adjacent text
// across emphasis, but resolve a link destination or code span as one path.
func missingDreamPaths(t *testing.T, memories map[string]string, mount string) []string {
	t.Helper()
	paths := memoryPaths(memories)
	listed := make(map[string]bool)
	var prose strings.Builder
	var entry string
	flush := func() {
		if entry == "" {
			entry = firstDreamPath(prose.String(), mount, paths)
		}
		prose.Reset()
	}
	exact := func(token string) {
		flush()
		name := "/" + dreamRelativePath(token, mount)
		if _, ok := memories[name]; ok && entry == "" && name != "/MEMORY.md" {
			entry = name
		}
	}
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "head", "script", "style", "template":
				return
			case "a":
				for _, attr := range n.Attr {
					if attr.Key == "href" {
						if u, err := url.Parse(attr.Val); err == nil && u.Scheme == "" && u.Host == "" {
							exact(u.Path)
						}
					}
				}
				return
			case "code":
				if n.FirstChild != nil {
					exact(n.FirstChild.Data)
				}
				return
			}
		}
		if n.Type == html.TextNode {
			for part := range strings.Lines(n.Data) {
				prose.WriteString(strings.TrimSuffix(part, "\n"))
				if strings.HasSuffix(part, "\n") {
					flush()
					listed[entry] = true
					entry = ""
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(memoryMarkdown(t, memories["/MEMORY.md"]))
	flush()
	listed[entry] = true
	var missing []string
	for _, name := range paths {
		if name != "/MEMORY.md" && !listed[name] {
			missing = append(missing, name)
		}
	}
	return missing
}
