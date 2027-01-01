package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/derekhawker/codesitter/internal/model"
)

func runIndexForTest(t *testing.T, root, lang string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := Run([]string{"index", "--path", root, "--force", "--lang", lang, "--json"}, &out, &errOut); code != ExitOK {
		t.Fatalf("index failed with %d: %s", code, errOut.String())
	}
}

func TestCompactQueryOutputOrdersExactDeclarationsAndPutsWarningsLast(t *testing.T) {
	root := t.TempDir()
	goSource := `package ui

func appListRowButtonConfig() {}
func appListRowButton() {}
func appListRowButtonHighlight() {}
`
	if err := os.WriteFile(filepath.Join(root, "components.go"), []byte(goSource), 0o644); err != nil {
		t.Fatal(err)
	}
	runIndexForTest(t, root, "go")

	var out, errOut bytes.Buffer
	if code := Run([]string{"query", "find_declarations", "--path", root, "--symbol", "appListRowButton"}, &out, &errOut); code != ExitOK {
		t.Fatalf("query failed with %d: %s", code, errOut.String())
	}
	text := out.String()
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected header plus three result lines, got %q", text)
	}
	if !strings.Contains(lines[0], "find_declarations appListRowButton: 3 results") || !strings.Contains(lines[0], "(function)") {
		t.Fatalf("header should report intent, symbol, count, and kind once: %q", lines[0])
	}
	if lines[1] != "components.go:4: func appListRowButton()" {
		t.Fatalf("exact declaration should lead: %q", text)
	}
	if strings.Contains(text, "Evidence:") {
		t.Fatalf("compact output must not repeat evidence per line: %q", text)
	}

	tsSource := `function target() {}
// target appears in this comment
const value = target()
`
	if err := os.WriteFile(filepath.Join(root, "refs.ts"), []byte(tsSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := Run([]string{"index", "--path", root, "--force", "--lang", "go,ts", "--json"}, &bytes.Buffer{}, &bytes.Buffer{}); code != ExitOK {
		t.Fatalf("index go,ts failed with %d", code)
	}
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"query", "find_references", "--path", root, "--symbol", "target"}, &out, &errOut); code != ExitOK {
		t.Fatalf("reference query failed with %d: %s", code, errOut.String())
	}
	text = out.String()
	lines = strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected header, one result line, one warning, got %q", text)
	}
	if !strings.Contains(lines[0], "find_references target: 1 result") {
		t.Fatalf("header should report reference query once: %q", lines[0])
	}
	if lines[1] != "refs.ts:3: const value = target()" {
		t.Fatalf("reference should be compact file:line:snippet and skip comments/declarations: %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "Warning: ") || strings.Count(text, "(text_match)") != 1 || strings.Contains(lines[1], "(text_match)") {
		t.Fatalf("warnings should appear once at the bottom and metadata should not repeat per line: %q", text)
	}
}

func TestQueryContextUsesIndexedSnapshotAndStructuredJSON(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "calls.ts")
	source := `function target() {}
function caller() {
  const before = 1
  target()
  const after = 2
}
`
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	runIndexForTest(t, root, "ts")
	if err := os.WriteFile(path, []byte("function target() {}\n// changed on disk without reindexing\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if code := Run([]string{"query", "find_references", "--path", root, "--symbol", "target", "--context", "1"}, &out, &errOut); code != ExitOK {
		t.Fatalf("context query failed with %d: %s", code, errOut.String())
	}
	text := out.String()
	before := strings.Index(text, "calls.ts-3-   const before = 1")
	match := strings.Index(text, "calls.ts:4: target()")
	after := strings.Index(text, "calls.ts-5-   const after = 2")
	if before < 0 || match < before || after < match {
		t.Fatalf("expected rg-style context from indexed snapshot around result, got %q", text)
	}
	if strings.Contains(text, "changed on disk") {
		t.Fatalf("context must come from the indexed snapshot, got %q", text)
	}

	out.Reset()
	errOut.Reset()
	if code := Run([]string{"query", "find_references", "--path", root, "--symbol", "target", "--context", "1", "--json"}, &out, &errOut); code != ExitOK {
		t.Fatalf("json context query failed with %d: %s", code, errOut.String())
	}
	var response model.QueryResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Results) != 1 {
		t.Fatalf("expected one reference, got %#v", response.Results)
	}
	result := response.Results[0]
	if len(result.ContextBefore) != 1 || result.ContextBefore[0].Line != 3 || !strings.Contains(result.ContextBefore[0].Text, "const before = 1") {
		t.Fatalf("expected structured before context, got %#v", result.ContextBefore)
	}
	if len(result.ContextAfter) != 1 || result.ContextAfter[0].Line != 5 || !strings.Contains(result.ContextAfter[0].Text, "const after = 2") {
		t.Fatalf("expected structured after context, got %#v", result.ContextAfter)
	}

	for _, invalid := range []string{"-1", "21"} {
		out.Reset()
		errOut.Reset()
		if code := Run([]string{"query", "find_references", "--path", root, "--symbol", "target", "--context", invalid}, &out, &errOut); code != ExitInvalidInput {
			t.Fatalf("context %s should be rejected, got %d", invalid, code)
		}
	}
}

func TestQueryFiltersApplyBeforeLimit(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"a_test.go":       "package p\nfunc target() {}\n",
		"b.go":            "package p\nfunc target() {}\nfunc caller() { target() }\n",
		"tests/c_test.go": "package p\nfunc target() {}\n",
		"nested/d.ts":     "function target() {}\nfunction caller() { target() }\n",
	}
	for name, source := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code := Run([]string{"index", "--path", root, "--force", "--lang", "go,ts", "--json"}, &bytes.Buffer{}, &bytes.Buffer{}); code != ExitOK {
		t.Fatalf("index failed with %d", code)
	}

	query := func(args ...string) model.QueryResponse {
		t.Helper()
		var out, errOut bytes.Buffer
		fullArgs := append([]string{"query"}, args...)
		fullArgs = append(fullArgs, "--path", root, "--json")
		if code := Run(fullArgs, &out, &errOut); code != ExitOK {
			t.Fatalf("query %v failed with %d: %s", args, code, errOut.String())
		}
		var response model.QueryResponse
		if err := json.Unmarshal(out.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}

	all := query("find_declarations", "--symbol", "target", "--limit", "1")
	if len(all.Results) != 1 || all.Results[0].File != "a_test.go" {
		t.Fatalf("unfiltered limit should return first file, got %#v", all.Results)
	}
	noTests := query("find_declarations", "--symbol", "target", "--limit", "1", "--exclude-tests")
	if len(noTests.Results) != 1 || noTests.Results[0].File != "b.go" {
		t.Fatalf("--exclude-tests should filter before limit, got %#v", noTests.Results)
	}
	refsNoTests := query("find_references", "--symbol", "target", "--limit", "1", "--exclude-tests", "--glob", "*.go")
	if len(refsNoTests.Results) != 1 || refsNoTests.Results[0].File != "b.go" {
		t.Fatalf("reference filters should apply before limit, got %#v", refsNoTests.Results)
	}
	nested := query("find_declarations", "--symbol", "target", "--glob", "nested/**/*.ts")
	if len(nested.Results) != 1 || nested.Results[0].File != "nested/d.ts" {
		t.Fatalf("path glob should match relative paths, got %#v", nested.Results)
	}
	negated := query("find_declarations", "--symbol", "target", "--glob", "**/*.go", "--glob", "!**/*_test.go")
	if len(negated.Results) != 1 || negated.Results[0].File != "b.go" {
		t.Fatalf("negated glob should exclude tests, got %#v", negated.Results)
	}

	var out, errOut bytes.Buffer
	if code := Run([]string{"query", "find_declarations", "--path", root, "--symbol", "target", "--glob", "["}, &out, &errOut); code != ExitInvalidInput {
		t.Fatalf("invalid glob should fail with invalid input, got %d", code)
	}
}

func TestPlainQueryNotIndexedShowsMessage(t *testing.T) {
	root := t.TempDir()
	var out, errOut bytes.Buffer
	if code := Run([]string{"query", "find_declarations", "--path", root, "--symbol", "missing"}, &out, &errOut); code != ExitNotIndexed {
		t.Fatalf("expected not indexed exit %d, got %d", ExitNotIndexed, code)
	}
	if !strings.Contains(out.String(), "Project is not indexed") || strings.Contains(out.String(), "0 results") {
		t.Fatalf("plain error output should show the error message, got %q", out.String())
	}
}
