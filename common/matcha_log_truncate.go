package common

import (
	"fmt"
	"unicode/utf8"
)

// Fork-only (抹茶公益站): TruncateForLog bounds text a user controls (a model
// name, a request path) before it is written to the server log, which is
// kept on disk without rotation by age. It cuts on a rune boundary and says
// how long the original was.
func TruncateForLog(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return fmt.Sprintf("%s…[truncated, %d chars]", string(runes[:limit]), len(runes))
}
