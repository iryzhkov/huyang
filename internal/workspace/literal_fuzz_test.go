package workspace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// Property tests for the replace_literal path. Each fuzz target states the
// properties a caller relies on and checks them for arbitrary documents and
// literals; the seed corpus runs with every ordinary `go test`, and
// `go test -fuzz=<target>` searches for new counterexamples.

const fuzzDocument = "doc.txt"

// fuzzWorkspace opens a workspace holding one document. It reports false
// when the content is not something the workspace treats as a text file, so
// the caller can skip the input rather than fail on it.
func fuzzWorkspace(t *testing.T, content string) (*Workspace, string, bool) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, fuzzDocument), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace, err := Open(OpenOptions{Kind: KindProject, Root: root, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	read, err := workspace.Read(fuzzDocument)
	if err != nil || !bytes.Equal(read.Content, []byte(content)) {
		return nil, "", false
	}
	return workspace, root, true
}

// diskContent reads the raw bytes, which may no longer be text after a
// replacement that inserted a NUL byte.
func diskContent(t *testing.T, root string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, fuzzDocument))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// FuzzLiteralLocateAndReplace checks, for any document and literal:
//
//   - Exact hits are exactly the leftmost non-overlapping occurrences, with
//     correct line and rune column, and replacing them gives the same bytes
//     as strings.ReplaceAll, both in preview and on disk; a preview leaves
//     the disk alone. Replacing every occurrence of a file is one write, so
//     a replacement that turns the document into binary cannot fail half
//     way through. The fuzzer found that case: with one write per
//     occurrence, the first write inserted a NUL byte and the next one was
//     refused because the file was no longer text. The seed with "\x00"
//     is a minimal instance.
//   - Whitespace-normalised hits are reported only when there is no exact
//     occurrence, each covers text that normalises to the requested text,
//     and a hit starts on whitespace only when that whitespace is the
//     line's indentation. A hit that swallowed the spaces before a word in
//     the middle of a line would make "retry with the actual text" delete
//     them.
//   - When a uniform indentation prefix is reported, adjusting the requested
//     text by it reproduces the matched document text line by line, which is
//     what makes adjusting the replacement the same way correct.
func FuzzLiteralLocateAndReplace(f *testing.F) {
	f.Add("one two one\n", "one", "1")
	f.Add("aaaa", "aa", "a")
	f.Add("total += total\n", "total", "total total")
	f.Add("func f() {\n\tif a {\n\t\treturn 1\n\t}\n}\n", "if a {\n\treturn 1\n}\n", "if b {\n\treturn 2\n}\n")
	f.Add("func f() {\n\tif a {\n\t\treturn 1\n\t}\n}\n", "    if a {\n        return 1\n    }\n", "x")
	f.Add("x = foo(a,  b)\n", "foo(a, b)", "foo(a, c)")
	f.Add("key:\tvalue\r\nnext:  value\r\n", "next: value", "next: other")
	f.Add("héllo wörld\nhéllo  wörld\n", "wörld", "world")
	f.Add("abc  \ndef\n", "\ndef", "\nxyz")
	f.Add("aa", "a", "\x00")
	// Found by the fuzzer: a match starting mid-line has an unindented first
	// line, so a prefix found on a later line is not uniform.
	f.Add("x = 1\n }\n", "1\n}", "2\n}")
	f.Fuzz(func(t *testing.T, content, old, replacement string) {
		if old == "" || len(content) > 2048 || len(old) > 128 || len(replacement) > 128 ||
			!utf8.ValidString(content) || strings.ContainsRune(content, 0) {
			return
		}
		workspace, root, ok := fuzzWorkspace(t, content)
		if !ok {
			return
		}
		match, err := workspace.LocateLiteral(fuzzDocument, old)
		if err != nil {
			t.Fatalf("LocateLiteral: %v", err)
		}
		if match.Normalised {
			checkNormalisedHits(t, content, old, match)
			return
		}
		checkExactHits(t, content, old, match.Hits)
		if len(match.Hits) == 0 {
			return
		}
		want := strings.ReplaceAll(content, old, replacement)
		preview, err := workspace.ReplaceLiteral(workspace.Identity().ID, match.Hits, []byte(replacement), true)
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if got := string(preview.Files[0].After); got != want {
			t.Fatalf("preview after = %q, want %q", got, want)
		}
		if got := diskContent(t, root); got != content {
			t.Fatalf("preview changed the disk to %q", got)
		}
		change, err := workspace.ReplaceLiteral(workspace.Identity().ID, match.Hits, []byte(replacement), false)
		if err != nil {
			t.Fatalf("replace: %v", err)
		}
		if got := diskContent(t, root); got != want {
			t.Fatalf("disk after = %q, want %q", got, want)
		}
		if got := string(change.Files[0].After); got != want {
			t.Fatalf("reported after = %q, want %q", got, want)
		}
		if change.Replacements != len(match.Hits) {
			t.Fatalf("replacements = %d, want %d", change.Replacements, len(match.Hits))
		}
	})
}

func checkExactHits(t *testing.T, content, old string, hits []LiteralHit) {
	t.Helper()
	if want := strings.Count(content, old); len(hits) != want {
		t.Fatalf("%d exact hits, want %d", len(hits), want)
	}
	previous := 0
	for _, hit := range hits {
		if hit.ByteStart < previous || hit.ByteEnd-hit.ByteStart != len(old) || content[hit.ByteStart:hit.ByteEnd] != old {
			t.Fatalf("hit %+v does not cover %q in order", hit, old)
		}
		prefix := content[:hit.ByteStart]
		line := strings.Count(prefix, "\n") + 1
		column := utf8.RuneCountInString(prefix[strings.LastIndex(prefix, "\n")+1:]) + 1
		if hit.Line != line || hit.Column != column {
			t.Fatalf("hit %+v, want line %d column %d", hit, line, column)
		}
		previous = hit.ByteEnd
	}
}

func checkNormalisedHits(t *testing.T, content, old string, match LiteralMatch) {
	t.Helper()
	if strings.Contains(content, old) {
		t.Fatalf("normalised match reported although %q occurs exactly", old)
	}
	if len(match.Hits) == 0 {
		t.Fatal("normalised match without hits")
	}
	wanted, _ := normaliseWhitespace([]byte(old))
	previous := 0
	for _, hit := range match.Hits {
		if hit.ByteStart < previous || hit.ByteEnd < hit.ByteStart || hit.ByteEnd > len(content) {
			t.Fatalf("hit %+v is out of order or outside the document", hit)
		}
		text := content[hit.ByteStart:hit.ByteEnd]
		if got, _ := normaliseWhitespace([]byte(text)); !bytes.Equal(got, wanted) {
			t.Fatalf("hit text %q normalises to %q, want %q", text, got, wanted)
		}
		if start := hit.ByteStart; start < hit.ByteEnd && (content[start] == ' ' || content[start] == '\t') {
			lineStart := strings.LastIndex(content[:start], "\n") + 1
			if strings.Trim(content[lineStart:start], " \t") != "" {
				t.Fatalf("hit %q starts on whitespace inside line %d instead of at its indentation", text, hit.Line)
			}
		}
		previous = hit.ByteEnd
	}
	if match.Actual != content[match.Hits[0].ByteStart:match.Hits[0].ByteEnd] {
		t.Fatalf("actual %q is not the first hit's text", match.Actual)
	}
	if match.IndentPrefix == "" {
		return
	}
	adjusted := strings.Split(strings.TrimRight(match.AdjustIndentation(old), "\n"), "\n")
	actual := strings.Split(strings.TrimRight(match.Actual, "\n"), "\n")
	if len(adjusted) != len(actual) {
		t.Fatalf("adjusted %q and actual %q differ in line count", adjusted, actual)
	}
	for index := range adjusted {
		if strings.TrimSpace(adjusted[index]) != "" && adjusted[index] != actual[index] {
			t.Fatalf("adjusting %q by %q gives line %q, document has %q", old, match.IndentPrefix, adjusted[index], actual[index])
		}
	}
}

// A whole-file replacement of the same length quotes the change it made, in
// preview and on apply; it used to quote an empty span because the patch was
// computed before the replacement was spliced in.
func TestReplaceLiteralWholeFilePatchQuotesTheChange(t *testing.T) {
	for _, preview := range []bool{true, false} {
		workspace := literalWorkspace(t, map[string]string{"a.txt": "abc"})
		match, err := workspace.LocateLiteral("a.txt", "abc")
		if err != nil {
			t.Fatal(err)
		}
		change, err := workspace.ReplaceLiteral(workspace.Identity().ID, match.Hits, []byte("XYZ"), preview)
		if err != nil {
			t.Fatal(err)
		}
		if patch := change.Patches[0]; !strings.Contains(patch, `-"abc"`) || !strings.Contains(patch, `+"XYZ"`) {
			t.Fatalf("preview=%v patch = %q", preview, patch)
		}
	}
}

// The single write of a literal replacement is bound to the bytes its after
// image was computed from: if the file no longer holds them when it is
// reread for the journal, the write is refused and the file left alone.
func TestApplyFileFromRefusesChangedPreimage(t *testing.T) {
	workspace := literalWorkspace(t, map[string]string{"a.txt": "current\n"})
	read, err := workspace.Read("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = workspace.applyFileFrom(workspace.Identity().ID, "a.txt", read.Snapshot.Revision, []byte("older\n"), []byte("after\n"))
	var conflict *Conflict
	if !errors.As(err, &conflict) || conflict.Code != ConflictDocumentChanged {
		t.Fatalf("err = %v, want a document-changed conflict", err)
	}
	if after, _ := workspace.Read("a.txt"); string(after.Content) != "current\n" {
		t.Fatalf("file changed to %q", after.Content)
	}
	if _, _, err := workspace.applyFileFrom(workspace.Identity().ID, "a.txt", read.Snapshot.Revision, read.Content, []byte("after\n")); err != nil {
		t.Fatalf("matching preimage refused: %v", err)
	}
}

// FuzzChangedSpan checks that the span a patch quotes reconstructs the new
// document from the old one and lies inside it.
func FuzzChangedSpan(f *testing.F) {
	f.Add([]byte("package main\n"), []byte("package other\n"))
	f.Add([]byte("aaa"), []byte("aaaa"))
	f.Add([]byte("abcabc"), []byte("abc"))
	f.Add([]byte(""), []byte("x"))
	f.Fuzz(func(t *testing.T, before, after []byte) {
		start, end, replacement := changedSpan(before, after)
		if start < 0 || start > end || end > len(before) {
			t.Fatalf("span %d:%d outside %d bytes", start, end, len(before))
		}
		rebuilt := append(append(append([]byte(nil), before[:start]...), replacement...), before[end:]...)
		if !bytes.Equal(rebuilt, after) {
			t.Fatalf("span %d:%d with %q rebuilds %q, want %q", start, end, replacement, rebuilt, after)
		}
	})
}
