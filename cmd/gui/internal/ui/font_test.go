package ui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
	"golang.org/x/image/font/sfnt"
)

// New translations must not silently switch to per-glyph system fallback.
func TestInterfaceFontCoversChinese(t *testing.T) {
	font, err := sfnt.Parse(interfaceFont)
	require.NoError(t, err)
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	var buf sfnt.Buffer
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, name, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		for node := range ast.Preorder(file) {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			value, err := strconv.Unquote(lit.Value)
			require.NoError(t, err)
			for _, r := range value {
				if !unicode.Is(unicode.Han, r) {
					continue
				}
				glyph, err := font.GlyphIndex(&buf, r)
				require.NoError(t, err)
				require.NotZero(t, glyph, "%s missing %q in NotoSansSC-UI.ttf", set.Position(lit.Pos()), r)
			}
		}
	}
}
