package builtin

import (
	"strings"

	"github.com/yuechen-li-dev/oct/internal/ast"
)

// PrintPart is an internal conversion inserted only in a print collection.
// '$' keeps the helper outside the vocabulary of source identifiers.
const PrintPart = "$printPart"

func IsPrintCollection(name string) bool {
	return name == "Print.Line" || name == "Print.CsvRow"
}

func PrintUnitSuffix(unit string) string {
	if strings.HasPrefix(unit, "1/") {
		// Keep the numerator in a reciprocal unit distinct from the value.
		return " " + unit
	}
	return unit
}

// PrintCollectionArgument gives a literal its String[] display context. A
// prebuilt String[] needs no conversion. Counts stay outside the conversion
// so the ordinary array evaluator can keep its repetition semantics.
func PrintCollectionArgument(expr ast.Expr) ast.Expr {
	literal := expr
	for {
		group, ok := literal.(ast.ParenExpr)
		if !ok {
			break
		}
		literal = group.Inner
	}
	array, ok := literal.(ast.ArrayLiteralExpr)
	if !ok {
		return expr
	}
	part := func(value ast.Expr) ast.Expr {
		return ast.CallExpr{Callee: ast.IdentifierExpr{Name: PrintPart}, Arguments: []ast.Expr{value}}
	}
	elements := make([]ast.Expr, len(array.Elements))
	for index, element := range array.Elements {
		if repeat, ok := element.(ast.RepeatExpr); ok {
			repeat.Value = part(repeat.Value)
			elements[index] = repeat
		} else {
			elements[index] = part(element)
		}
	}
	return ast.ArrayLiteralExpr{Elements: elements}
}
