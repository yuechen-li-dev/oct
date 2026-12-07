package build

import (
	"fmt"
	"strings"

	"github.com/yuechen-li-dev/oct/internal/builtin"
)

func compiledPrintUnitSuffix(argType string) string {
	unit := builtin.PrintUnitSuffix(scalarUnit(argType))
	if unit == "" {
		return ""
	}
	return fmt.Sprintf(" + %q", unit)
}

func emitGoPrintPartAssign(target, arg, argType string) (string, error) {
	base, _, _ := strings.Cut(argType, "<")
	expr, err := emitGoStringFromExpr(arg, base)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s = %s%s", target, expr, compiledPrintUnitSuffix(argType)), nil
}

const emitGoPrintText = `
func __octPrintText(text string) int {
	if _, err := fmt.Fprintln(os.Stdout, text); err != nil {
		panic(fmt.Errorf("runtime error: write stdout: %w", err))
	}
	return 0
}

`

const emitGoPrintCSVRow = `
func __octPrintCSVRow(fields []string) int {
	// CSV readers skip blank lines, so preserve a single empty cell explicitly.
	if len(fields) == 1 && fields[0] == "" {
		return __octPrintText("\"\"")
	}
	var row strings.Builder
	writer := csv.NewWriter(&row)
	if err := writer.Write(fields); err != nil {
		panic(fmt.Errorf("runtime error: write stdout: %w", err))
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		panic(fmt.Errorf("runtime error: write stdout: %w", err))
	}
	if _, err := fmt.Fprint(os.Stdout, row.String()); err != nil {
		panic(fmt.Errorf("runtime error: write stdout: %w", err))
	}
	return 0
}

`
