package caddyfile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLexer_BackslashPreservation(t *testing.T) {
	testCases := []struct {
		name  string
		input string
		want  []Token
	}{
		{
			name:  "trailing_backslash_at_eof",
			input: `C:\site\`,
			want: []Token{
				{Line: 1, Text: `C:\site\`},
			},
		},
		{
			name:  "standalone_backslash_at_eof",
			input: `\`,
			want: []Token{
				{Line: 1, Text: `\`},
			},
		},
		{
			name:  "trailing_backslash_before_space",
			input: `C:\site\ 200`,
			want: []Token{
				{Line: 1, Text: `C:\site\`},
				{Line: 1, Text: "200"},
			},
		},
		{
			name:  "standalone_backslash_between_spaces",
			input: `a \ b`,
			want: []Token{
				{Line: 1, Text: "a"},
				{Line: 1, Text: `\`},
				{Line: 1, Text: "b"},
			},
		},
		{
			name:  "lf_line_continuation_preserved",
			input: "foo \\\nbar",
			want: []Token{
				{Line: 1, Text: "foo"},
				{Line: 1, Text: "bar"},
			},
		},
		{
			name:  "crlf_line_continuation_preserved",
			input: "foo \\\r\nbar",
			want: []Token{
				{Line: 1, Text: "foo"},
				{Line: 1, Text: "bar"},
			},
		},
		{
			name:  "comment_ending_with_backslash_at_eof",
			input: "foo\n# trailing\\",
			want: []Token{
				{Line: 1, Text: "foo"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tokens, err := allTokens("", []byte(tc.input))
			require.NoError(t, err)
			assert.Equal(t, tc.want, tokens)
		})
	}
}
