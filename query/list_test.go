package query_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// listFields is a genre field whose names are upper-cased for a key, and whose blank ones name nothing.
var listFields = query.FieldMap{"genre": {Expr: "g.text", Kind: query.KindText, List: &query.ListColumn{
	IDExpr: "pi.id",
	Named: func(values []string) (string, []any, []string) {
		var args []any
		var rest []string
		for _, v := range values {
			if k := strings.ToUpper(strings.TrimSpace(v)); k != "" {
				args = append(args, k)
			} else {
				rest = append(rest, v)
			}
		}
		if args == nil {
			return "", nil, rest
		}
		return "SELECT named", args, rest
	},
	Like: func(op query.Op, value, pattern string) (string, []any, bool) {
		return "SELECT like", []any{pattern, strings.Repeat(value, 3)}, value == ";"
	},
}}}

// TestCompileListColumn: a condition on a name asks for the item's id, one on nothing the text, and
// any other operator, a sort included, reads the text.
func TestCompileListColumn(t *testing.T) {
	t.Parallel()
	values := func(op query.Op, vals ...any) query.Cond {
		return query.Cond{Field: "genre", Op: op, Values: vals}
	}
	for _, c := range []struct {
		cond query.Cond
		want string
		args []any
	}{
		{query.Cond{Field: "genre", Op: query.OpIs, Value: "Rock"}, "(pi.id IN (SELECT named))", []any{"ROCK"}},
		{query.Cond{Field: "genre", Op: query.OpIsNot, Value: "Rock"}, "NOT (pi.id IN (SELECT named))", []any{"ROCK"}},
		{query.Cond{Field: "genre", Op: query.OpIs, Value: 80}, "(pi.id IN (SELECT named))", []any{"80"}},
		{query.Cond{Field: "genre", Op: query.OpIs, Value: ""}, "(g.text IN (?))", []any{""}},
		{query.Cond{Field: "genre", Op: query.OpIsNot, Value: ""}, "NOT (g.text IN (?))", []any{""}},
		{query.Cond{Field: "genre", Op: query.OpIs}, "(g.text IN (?))", []any{nil}},
		{values(query.OpIn, "Rock", "", "Dub"), "(pi.id IN (SELECT named) OR g.text IN (?))", []any{"ROCK", "DUB", ""}},
		{values(query.OpNotIn, "Rock", "Dub"), "NOT (pi.id IN (SELECT named))", []any{"ROCK", "DUB"}},
		{values(query.OpIn), "1=0", nil},
		{values(query.OpNotIn), "1=1", nil},
		{query.Cond{Field: "genre", Op: query.OpContains, Value: "50%"}, "pi.id IN (SELECT like)", []any{`%50\%%`, "50%50%50%"}},
		{query.Cond{Field: "genre", Op: query.OpContains, Value: ";"}, `(pi.id IN (SELECT like) OR g.text LIKE ? ESCAPE '\')`, []any{"%;%", ";;;", "%;%"}},
		{query.Cond{Field: "genre", Op: query.OpStartsWith, Value: ""}, `g.text LIKE ? ESCAPE '\'`, []any{"%"}},
		{query.Cond{Field: "genre", Op: query.OpGt, Value: "M"}, "g.text > ?", []any{"M"}},
		{query.Cond{Field: "genre", Op: query.OpIsMissing}, "(g.text IS NULL OR g.text = '')", nil},
	} {
		got, err := query.Compile(query.Query{Entity: query.EntityItems, Where: c.cond, Sorts: []query.Sort{{Field: "genre"}}}, listFields)
		if err != nil {
			t.Errorf("%+v: %v", c.cond, err)
			continue
		}
		if got.Where != c.want || !reflect.DeepEqual(got.Args, c.args) || got.OrderBy != "g.text ASC" {
			t.Errorf("%+v compiles to %q %q, by %q, want %q %q", c.cond, got.Where, got.Args, got.OrderBy, c.want, c.args)
		}
	}
	// A pattern the column makes is held to SQLite's limit too.
	long := query.Cond{Field: "genre", Op: query.OpContains, Value: strings.Repeat("a", query.MaxLikePatternBytes/2)}
	if _, err := query.Compile(query.Query{Entity: query.EntityItems, Where: long}, listFields); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a pattern over the limit: err = %v, want CodeInvalid", err)
	}
}
