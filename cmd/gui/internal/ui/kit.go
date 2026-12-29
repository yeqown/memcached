package ui

import (
	"strings"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"
	"github.com/wailsapp/wails/v3/pkg/fluidui/lucide"
	"github.com/wailsapp/wails/v3/pkg/fluidui/skins"
	"github.com/wailsapp/wails/v3/pkg/fluidui/syntax"
)

type element = f.Element

func theme(mode string) skins.Family {
	family, _ := skins.Lookup(skins.Borealis)
	light, dark := &family.Light, &family.Dark
	light.Primary = f.RGB(0x066fe6)
	light.PrimaryForeground = f.RGB(0xffffff)
	light.Background = f.RGB(0xffffff)
	light.Sidebar = f.RGB(0xeff2f6)
	light.Muted = f.RGB(0xf6f8fb)
	light.Accent = f.RGB(0xd8e8fd)
	light.Foreground = f.RGB(0x19202c)
	light.MutedForeground = f.RGB(0x586674)
	light.Border = f.RGB(0xdce2ea)
	dark.Primary = f.RGB(0x2272d5)
	dark.PrimaryForeground = f.RGB(0xffffff)
	dark.Sidebar = f.RGB(0x25282f)
	dark.Background = f.RGB(0x1e2025)
	dark.Muted = f.RGB(0x292d35)
	dark.Accent = f.RGB(0x27496e)
	dark.Border = f.RGB(0x3a3e46)
	switch mode {
	case "dark":
		family.Light = family.Dark
	case "light":
		family.Dark = family.Light
	}
	return family
}
func icon(name string) lucide.Icon { i, _ := lucide.Lookup(name); return i }
func symbol(name string, size float64) element {
	return f.NewIcon(icon(name), f.IconOptions{Color: f.ColorPrimary}).Size(size, size)
}
func txt(s string) element   { return f.Text(s).FontSize(14) }
func label(s string) element { return f.NewText(s, f.TextProps{Size: 13, Truncate: true}).Muted() }
func title(s string) element { return f.NewText(s, f.TextProps{Size: 18, Weight: 600, Truncate: true}) }
func mono(s string) element {
	return f.NewText(s, f.TextProps{Size: 14, Truncate: true}).WithFontFamily(f.MonospaceFont)
}
func col(children ...element) element { return f.FlexColumn(children...).Gap(10) }
func row(children ...element) element { return f.FlexRow(children...).Align(f.AlignCenter).Gap(10) }
func space() element                  { return f.FlexColumn().Grow(1) }
func rule() element {
	return f.FlexColumn().Height(f.Px(1)).NoShrink().Background(f.Solid(f.ColorBorder))
}
func button(s, i string, v f.Variant, fn func()) element {
	return f.NewButton(s, f.ButtonProps{Variant: v, Icons: f.IconSlots{Leading: icon(i)}, OnClick: fn}).Height(f.Px(33)).NoShrink()
}
func action(s, i string, fn func()) element { return button(s, i, f.Default, fn) }
func btn(s, i string, fn func()) element    { return button(s, i, f.Outline, fn) }
func tool(s, i string, fn func()) element {
	return f.NewButton(s, f.ButtonProps{Variant: f.Ghost, IconOnly: true, Icons: f.IconSlots{Leading: icon(i)}, OnClick: fn}).Size(32, 32).NoShrink()
}
func tab(s, i string, on bool, fn func()) element {
	v := f.Ghost
	if on {
		v = f.Secondary
	}
	e := button(s, i, v, fn)
	if on {
		e = e.Background(f.Solid(f.ColorAccent)).Radius(8)
	}
	return e
}

const listInset = 12

// Keep the whole row clickable. Flex alignment alone would only move the
// button, leaving the icon and label centred inside it.
func listButton(b element) element {
	b.Widget.LabelStart = true
	return b.Padding(0, listInset)
}

// An inline link or disclosure starts flush with the surrounding text.
func inlineButton(b element) element {
	b.Widget.LabelStart = true
	return b.Padding(0, listInset, 0, 0).AlignSelf(f.AlignStart)
}

func field(name, placeholder string, p *string) element {
	return f.NewInput(f.InputProps{Placeholder: placeholder, Value: *p, OnChange: func(v string) { *p = v }}).AccessibleName(name).Fluid().Height(f.Px(35))
}
func area(name string, p *string) element {
	return f.NewTextarea(f.TextareaProps{Value: *p, OnChange: func(v string) { *p = v }, LineNumbers: true}).AccessibleName(name).WithFontFamily(f.MonospaceFont).Fluid().Grow(1).MinHeight(f.Px(84))
}
func choice(name, value string, options []string, onChange func(string)) element {
	items := make([]f.SelectOption, len(options))
	for i, s := range options {
		items[i] = f.SelectOption{Value: s, Label: s}
	}
	return f.NewSelect(f.SelectProps{Value: value, Options: items, OnChange: onChange}).AccessibleName(name).Height(f.Px(34)).Fluid()
}
func check(name string, value bool, change func(bool)) element {
	return row(f.NewCheckbox(f.CheckboxProps{Checked: value, OnChange: change}).AccessibleName(name), txt(name)).Gap(7)
}
func line(name string, e element) element {
	return row(label(name).Width(f.Px(136)), e.Grow(1)).NoShrink()
}
func scroll(e ...element) element {
	return scrollColumn(col(e...).Padding(1, 5))
}
func scrollList(items ...element) element {
	return scrollColumn(col(items...).Gap(4).Padding(2, 0))
}
func scrollColumn(content element) element {
	return f.ScrollArea(content.Width(f.Percent(100))).Grow(1).MinHeight(f.Px(0))
}
func document(s string, json bool) element {
	o := f.TextViewOptions{Text: strings.ToValidUTF8(s, "�"), LineNumbers: true}
	if json {
		o.Language = syntax.JSON
	}
	return f.NewTextView(o).Grow(1).MinHeight(f.Px(45)).Fluid()
}

// FluidUI may publish accessibility rows before the grid has a viewport.
// Provide column widths before the first layout for both results tables.
func resultGrid(columns []f.DataGridColumn, rows []f.DataGridRow, selectRow, open func(string), empty string) element {
	layout := make([]f.DataGridColumnLayout, len(columns))
	for i, c := range columns {
		layout[i] = f.DataGridColumnLayout{ID: c.ID, Width: c.Width}
	}
	return f.NewDataGrid(f.DataGridOptions{
		Columns: columns, ColumnLayout: layout, Rows: rows, RowHeight: 31, FontSize: 13,
		PageSize: 100, OnSelect: selectRow, OnActivate: open, Empty: empty,
	}).Grow(1).Fluid()
}
