package interpret

import (
	"encoding/csv"
	"fmt"
	"strings"
)

func (i interpreter) writePrintCollection(callee string, parts Value) error {
	if parts.Kind != ValueArray {
		return fmt.Errorf("runtime invariant violation: %s expects String[]", callee)
	}
	text := make([]string, len(parts.Array))
	for index, part := range parts.Array {
		if part.Kind != ValueString {
			return fmt.Errorf("runtime invariant violation: %s collection element is %s", callee, part.Kind)
		}
		text[index] = part.Text
	}
	if callee == "Print.Line" {
		_, err := fmt.Fprintln(i.stdout, strings.Join(text, ""))
		return err
	}
	// CSV readers skip blank lines, so preserve a single empty cell explicitly.
	if len(text) == 1 && text[0] == "" {
		_, err := fmt.Fprintln(i.stdout, "\"\"")
		return err
	}
	var row strings.Builder
	writer := csv.NewWriter(&row)
	if err := writer.Write(text); err != nil {
		return err
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return err
	}
	_, err := fmt.Fprint(i.stdout, row.String())
	return err
}
