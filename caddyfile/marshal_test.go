package caddyfile

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig"
	officialcaddyfile "github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	_ "github.com/caddyserver/caddy/v2/modules/standard" // plug standard HTTP modules
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMarshalUnmarshal(t *testing.T) {
	const folder = "./testdata/marshal"

	// load the list of test files from the dir
	files, err := os.ReadDir(folder)
	if err != nil {
		t.Errorf("failed to read process dir: %s", err)
	}

	// prep a regexp to fix strings on windows
	winNewlines := regexp.MustCompile(`\r?\n`)

	for _, f := range files {
		if f.IsDir() {
			continue
		}

		// read the test file
		filename := f.Name()

		t.Run(filename, func(t *testing.T) {
			data, err := os.ReadFile(folder + "/" + filename)
			if err != nil {
				t.Errorf("failed to read %s dir: %s", filename, err)
			}

			// replace windows newlines in the json with unix newlines
			content := winNewlines.ReplaceAllString(string(data), "\n")

			// split two Caddyfile parts
			parts := strings.Split(content, "----------\n")
			beforeCaddyfile, expectedCaddyfile := parts[0], parts[1]

			container, _ := Unmarshal([]byte(beforeCaddyfile))
			result := string(container.Marshal())

			actualCaddyfile := string(result)

			// compare the actual and expected Caddyfiles
			assert.Equal(t, expectedCaddyfile, actualCaddyfile,
				"failed to process in %s", filename)
		})
	}
}

func TestMarshal_SpecialSyntaxArgsRoundTripWithCaddy(t *testing.T) {
	testCases := []struct {
		name      string
		args      []string
		wantLines [][]string
	}{
		{
			name:      "open_brace",
			args:      []string{"{", "200"},
			wantLines: [][]string{{"respond", "{", "200"}, {"header", "X-Ok", "1"}},
		},
		{
			name:      "close_brace",
			args:      []string{"}", "200"},
			wantLines: [][]string{{"respond", "}", "200"}, {"header", "X-Ok", "1"}},
		},
		{
			name:      "backtick_and_trailing_backslash_mid_line",
			args:      []string{"a`b\\", "200"},
			wantLines: [][]string{{"respond", "a`b\\", "200"}, {"header", "X-Ok", "1"}},
		},
		{
			name:      "backtick_and_trailing_backslash_end_of_line",
			args:      []string{"a`b\\"},
			wantLines: [][]string{{"respond", "a`b\\"}, {"header", "X-Ok", "1"}},
		},
		{
			name:      "backtick_space_and_trailing_backslash",
			args:      []string{"a `b\\", "200"},
			wantLines: [][]string{{"respond", "a `b\\", "200"}, {"header", "X-Ok", "1"}},
		},
		{
			name:      "backtick_and_escaped_quote",
			args:      []string{"`a\\\"b", "200"},
			wantLines: [][]string{{"respond", "`a\\\"b", "200"}, {"header", "X-Ok", "1"}},
		},
		{
			name:      "backtick_trailing_backslash_and_eof_marker",
			args:      []string{"EOF`a\\", "200"},
			wantLines: [][]string{{"respond", "EOF`a\\", "200"}, {"header", "X-Ok", "1"}},
		},
	}

	adapter := caddyconfig.GetAdapter("caddyfile")
	require.NotNil(t, adapter)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			root := CreateContainer()
			site := CreateBlock()
			site.AddKeys("localhost")

			respond := CreateBlock()
			respond.Order = 0
			respond.AddKeys("respond")
			respond.AddKeys(tc.args...)
			site.AddBlock(respond)

			header := CreateBlock()
			header.Order = 1
			header.AddKeys("header", "X-Ok", "1")
			site.AddBlock(header)

			root.AddBlock(site)

			marshaled := root.Marshal()

			tokens, err := officialcaddyfile.Tokenize(marshaled, "Caddyfile")
			require.NoError(t, err, "caddyfile:\n%s", string(marshaled))

			var expected []string
			expected = append(expected, "localhost", "{")
			for _, line := range tc.wantLines {
				expected = append(expected, line...)
			}
			expected = append(expected, "}")

			texts := make([]string, len(tokens))
			for i, tok := range tokens {
				texts[i] = tok.Text
			}
			assert.Equal(t, expected, texts, "caddyfile:\n%s", string(marshaled))

			_, _, err = adapter.Adapt(marshaled, nil)
			assert.NoError(t, err, "caddyfile:\n%s", string(marshaled))
		})
	}
}

func TestUnmarshalMarshal_PreservesHeredoc(t *testing.T) {
	input := "localhost {\n\trespond <<EOF\n\tx\n\tEOF\n}\n"

	parsed, err := Unmarshal([]byte(input))
	require.NoError(t, err)

	marshaled := parsed.Marshal()
	assert.Contains(t, string(marshaled), "respond <<EOF\n")
	assert.NotContains(t, string(marshaled), "\"<<EOF\"")

	tokens, err := officialcaddyfile.Tokenize(marshaled, "Caddyfile")
	require.NoError(t, err, "caddyfile:\n%s", string(marshaled))
	texts := make([]string, len(tokens))
	for i, tok := range tokens {
		texts[i] = tok.Text
	}
	assert.Equal(t, []string{"localhost", "{", "respond", "x", "}"}, texts, "caddyfile:\n%s", string(marshaled))

	adapter := caddyconfig.GetAdapter("caddyfile")
	require.NotNil(t, adapter)
	_, _, err = adapter.Adapt(marshaled, nil)
	assert.NoError(t, err, "caddyfile:\n%s", string(marshaled))
}
