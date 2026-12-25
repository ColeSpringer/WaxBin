package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestLibraryMessagesNameNoCommand: a package a host embeds says what is wrong and leaves the
// command that mends it to the CLI, since a host has no such command to run. No string
// outside cmd names a command of this one, by its whole path ("db reset"), after its name
// ("waxbin merge") or set off as one ("`rm`"), or a flag. A command of one word is a word
// like any other, so alone it is let be.
func TestLibraryMessagesNameNoCommand(t *testing.T) {
	t.Parallel()
	names := commandWords(newRootCmd(&globals{}))
	// What messages say that holds a command's path in another sense, each longer than the
	// path, so that the command itself is still caught, and each counted, so that none
	// outlives its message.
	ordinary := map[string]int{
		"podcast download directory": 0, "a podcast episode": 0, "podcast auth secret": 0, "tag keys for": 0, "trash restore left": 0,
		"watch: podcast sync": 0, "watch: podcast retention": 0, "watch: inbox import": 0,
	}
	repo := filepath.Join("..", "..")
	fset := token.NewFileSet()
	files := 0
	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != repo && (strings.HasPrefix(d.Name(), ".") || path == filepath.Join(repo, "cmd")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		for _, s := range stringsIn(f) {
			text := s.text
			for phrase := range ordinary {
				if n := strings.Count(text, phrase); n > 0 {
					ordinary[phrase] += n
					text = strings.ReplaceAll(text, phrase, "")
				}
			}
			if word := names.find(text); word != "" {
				t.Errorf("%s names %q: %q", fset.Position(s.pos), word, s.text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Errorf("read %d files, want the whole library's", files)
	}
	for phrase, n := range ordinary {
		if n == 0 {
			t.Errorf("no message says %q any more; take it out of the test", phrase)
		}
	}
}

// TestCommandWordsFindsACommand: the guard above sees a command's path, with waxbin in front
// or not, and a flag, in a message built of pieces too, and lets be the words they are made of.
func TestCommandWordsFindsACommand(t *testing.T) {
	t.Parallel()
	names := commandWords(newRootCmd(&globals{}))
	for text, want := range map[string]string{
		"merge with `waxbin merge`":                       "waxbin merge",
		"use `podcast unfetch` to reclaim its bytes":      "podcast unfetch",
		"drop one root, or db reset plus rebuild":         "db reset",
		"run waxbin art unlock \x00":                      "waxbin art",
		"files; run scan --force":                         "--force",
		"set it without --write-back":                     "--write-back",
		"delete it with `rm`, then rescan":                "rm",
		"run `scan` again":                                "scan",
		"scan: library root is not reachable":             "",
		"unfetching the episode keeps it re-fetchable":    "",
		"cannot restore a file; pass force to overwrite":  "",
		"another waxbin holds the catalog":                "",
		"SELECT 1 -- a comment":                           "",
		"the db resets itself, and the art unlocks later": "",
	} {
		if got := names.find(text); got != want {
			t.Errorf("find(%q) = %q, want %q", text, got, want)
		}
	}
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\n"+
		"import \"db reset\"\ntype T struct { F int `json:\"db reset\"` }\n"+
		"var s = \"run `waxbin db \" + name + \"set`\" + (\" now \" + \"or later\")\n", parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	if got := stringsIn(f); len(got) != 1 || got[0].text != "run `waxbin db \x00set` now or later" {
		t.Errorf("strings = %+v, want the one message whole, without the import and the tag", got)
	}
}

// commandNames matches what names a command of the CLI in a message.
type commandNames []*regexp.Regexp

// commandWords reads the names off the command tree: each command after the root's own name
// or a backtick, each path of two words or more, and any long flag.
func commandWords(root *cobra.Command) commandNames {
	var tops, paths []string
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		for _, sub := range c.Commands() {
			for _, name := range append([]string{sub.Name()}, sub.Aliases...) {
				if path == "" {
					tops = append(tops, regexp.QuoteMeta(name))
				} else {
					paths = append(paths, regexp.QuoteMeta(path+" "+name))
				}
				walk(sub, strings.TrimSpace(path+" "+name))
			}
		}
	}
	walk(root, "")
	slices.Sort(paths)
	slices.Reverse(paths) // the longest path first
	const before, after = `(?:^|[^\w-])`, `(?:$|[^\w-])`
	return commandNames{
		regexp.MustCompile(fmt.Sprintf(`%s(%s (?:%s))%s`, before, root.Name(), strings.Join(tops, "|"), after)),
		regexp.MustCompile(fmt.Sprintf(`%s(%s)%s`, before, strings.Join(paths, "|"), after)),
		regexp.MustCompile(fmt.Sprintf("`(%s)[ `]", strings.Join(tops, "|"))),
		regexp.MustCompile(before + `(--[a-z][a-z-]*)`),
	}
}

// find returns the first name in text, "" for none.
func (n commandNames) find(text string) string {
	for _, re := range n {
		if m := re.FindStringSubmatch(text); m != nil {
			return m[1]
		}
	}
	return ""
}

// message is a string of a file, one built with + whole, a NUL standing for each piece that
// is no literal.
type message struct {
	pos  token.Pos
	text string
}

// stringsIn returns the strings of f, but for its import paths and struct tags.
func stringsIn(f *ast.File) []message {
	var out []message
	var text func(e ast.Expr) string
	text = func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.ParenExpr:
			return text(e.X)
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				return text(e.X) + text(e.Y)
			}
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				if s, err := strconv.Unquote(e.Value); err == nil {
					return s
				}
			}
		}
		return "\x00"
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.Field:
			n.Tag = nil // a struct tag is no message
		case *ast.BinaryExpr:
			if s := text(n); n.Op == token.ADD && strings.Trim(s, "\x00") != "" {
				out = append(out, message{n.Pos(), s})
				// The pieces were read as one; what a call among them holds is not.
				inspectPieces(n, &out)
				return false
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				out = append(out, message{n.Pos(), text(n)})
			}
		}
		return true
	})
	return out
}

// inspectPieces adds the strings inside the pieces of a built message that are no literal of
// their own, such as the arguments of a call.
func inspectPieces(e ast.Expr, out *[]message) {
	switch e := e.(type) {
	case *ast.ParenExpr:
		inspectPieces(e.X, out)
	case *ast.BinaryExpr:
		inspectPieces(e.X, out)
		inspectPieces(e.Y, out)
	case *ast.BasicLit:
	default:
		*out = append(*out, stringsIn(&ast.File{Name: ast.NewIdent("_"), Decls: []ast.Decl{&ast.GenDecl{
			Tok: token.VAR, Specs: []ast.Spec{&ast.ValueSpec{Names: []*ast.Ident{ast.NewIdent("_")}, Values: []ast.Expr{e}}}}}})...)
	}
}
