package tracing

import (
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTruncateSQL(t *testing.T) {
	assert.Equal(t, "SELECT 1", TruncateSQL("SELECT 1", 100))
	assert.Equal(t, "SELECT...", TruncateSQL("SELECT 1234567890", 9))

	// Multibyte UTF-8 must not split a rune in half.
	cyrillic := "SELECT 'Привет мир'"
	truncated := TruncateSQL(cyrillic, 14)
	require.True(t, utf8.ValidString(truncated), "truncated string must be valid UTF-8: %q", truncated)
	assert.LessOrEqual(t, len(truncated), 14)
	assert.Equal(t, "...", truncated[len(truncated)-3:])

	// Non-positive maxBytes falls back to DefaultMaxSQLBytes.
	long := make([]byte, DefaultMaxSQLBytes+100)
	for i := range long {
		long[i] = 'a'
	}
	res := TruncateSQL(string(long), 0)
	assert.Equal(t, DefaultMaxSQLBytes, len(res))
	assert.Equal(t, "...", res[len(res)-3:])
}
