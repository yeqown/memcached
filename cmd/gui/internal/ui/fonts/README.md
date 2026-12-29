# Noto Sans SC for FluidUI

The app embeds a subset of [Noto Sans SC 2.004](https://github.com/google/fonts/tree/a85815a42757630ce188fdad368c2dfc444d4773/ofl/notosanssc) from Google Fonts. Copyright 2014–2021 Adobe. The [SIL Open Font License 1.1](OFL.txt) is available under **Settings → General → Font license**.

The subset keeps the variable weight axis, GB 2312 characters, Latin text, punctuation, arrows and characters in the UI source. Keeping common Chinese and Latin glyphs together gives buttons and headings consistent weights. FluidUI can still use installed fonts for missing glyphs. Code and value viewers retain their monospace faces.

## Rebuild the subset

Normal builds use the checked-in file. Only maintainers updating the font need Python with fontTools 4.69.1. Download [the original variable font](https://raw.githubusercontent.com/google/fonts/a85815a42757630ce188fdad368c2dfc444d4773/ofl/notosanssc/NotoSansSC%5Bwght%5D.ttf) as `NotoSansSC.ttf` in `cmd/gui`. Its SHA-256 is `a3041811a78c361b1de50f953c805e0244951c21c5bd412f7232ef0d899af0da`. Run the following from that directory, then run `go test ./internal/ui`. Only the subset belongs in the repository.

```python
from pathlib import Path
from fontTools import subset
from fontTools.ttLib import TTFont

chars = set(range(0x20, 0x100))
for low, high in [(0x2000, 0x206F), (0x2190, 0x21FF), (0x3000, 0x303F), (0xFF00, 0xFFEF)]:
    chars.update(range(low, high + 1))
for path in Path("internal/ui").glob("*.go"):
    chars.update(map(ord, path.read_text(encoding="utf-8")))
for high in range(0xA1, 0xF8):
    for low in range(0xA1, 0xFF):
        chars.update(map(ord, bytes((high, low)).decode("gb2312", "ignore")))

font = TTFont("NotoSansSC.ttf", recalcTimestamp=False)
opts = subset.Options()
opts.name_IDs += [13, 14, 16, 17]
opts.name_languages = ["*"]
opts.layout_features = ["kern", "mark", "mkmk", "ccmp", "locl", "liga", "clig", "calt"]
subsetter = subset.Subsetter(options=opts)
subsetter.populate(unicodes=chars)
subsetter.subset(font)
font.save("internal/ui/fonts/NotoSansSC-UI.ttf")
```
