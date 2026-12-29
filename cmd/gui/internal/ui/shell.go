package ui

import (
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"
	f "github.com/wailsapp/wails/v3/pkg/fluidui"
)

type section struct {
	page, icon, title string
}

func (a *state) sections() []section {
	return []section{
		{"data", "search", a.tr("查询", "Query")},
		{"nodes", "server", a.tr("服务器监控", "Monitoring")},
		{"settings", "settings", a.tr("设置", "Settings")},
	}
}

func (a *state) section() string {
	switch a.page {
	case "edit":
		return "data"
	case "browse":
		return "nodes"
	case "general", "font-license":
		return "settings"
	default:
		return a.page
	}
}

func (a *state) screen() element {
	if a.confirm != nil {
		return a.confirmation().ID("screen").Fill()
	}
	var body element
	switch a.page {
	case "settings":
		body = a.profiles()
	case "general":
		body = a.general()
	case "font-license":
		body = col(row(btn(a.tr("返回设置", "Back to settings"), "arrow-left", func() { a.navigate("general") }), title("Noto Sans SC")),
			f.NewTextView(f.TextViewOptions{Text: fontLicense}).Grow(1).Fluid()).Padding(24)
	case "nodes":
		body = a.nodes()
	case "browse":
		body = a.browseKeys()
	case "edit":
		body = a.editor()
	default:
		body = a.data()
	}
	content := f.FlexColumn(a.toolbar(), rule(), body.Grow(1).MinHeight(f.Px(0)).ClipContent(), rule(), a.statusBar()).ID("main")
	if a.hideSide {
		return content.ID("screen").Fill()
	}
	size := a.cfg.Sidebar
	if size < 16 || size > 28 {
		size = 19
	}
	return f.NewResizable(f.ResizableProps{Options: f.ResizableOptions{Panels: map[string]f.ResizablePanelOptions{"side": {Size: size, MinSize: 16, MaxSize: 28}}}, OnCommit: func(p []f.ResizablePanelSize) {
		for _, v := range p {
			if v.ID == "side" {
				a.cfg.Sidebar = v.Size
			}
		}
	}}, a.sidebar().ID("side"), content).ID("screen").Fill()
}

func (a *state) toolbar() element {
	t := a.tr
	section := a.section()
	var heading string
	for _, item := range a.sections() {
		if item.page == section {
			heading = item.title
		}
	}
	switch a.page {
	case "edit":
		heading = t("编辑", "Edit")
	}
	bar := row(tool(t("侧栏", "Sidebar"), "panel-left", func() { a.hideSide = !a.hideSide; a.redraw() }), title(heading).NoShrink())
	switch section {
	case "settings":
		bar = bar.WithChildren(
			tab(t("连接管理", "Connections"), "database", a.page == "settings", func() { a.navigate("settings") }).ID("connections-tab"),
			tab(t("通用", "General"), "sliders-horizontal", a.page != "settings", func() { a.navigate("general") }).ID("general-tab"))
	case "nodes":
		bar = bar.WithChildren(
			tab(t("概览", "Overview"), "chart-line", a.page == "nodes", func() { a.navigate("nodes") }).ID("overview-tab"),
			tab(t("键浏览", "Browse keys"), "list", a.page == "browse", func() { a.navigate("browse") }).ID("browse-tab"))
	}
	bar = bar.WithChildren(space())
	if a.hideSide {
		bar = bar.WithChildren(a.connectionMenu().Width(f.Px(200)))
	}
	if a.busy && a.page != "nodes" {
		bar = bar.WithChildren(btn(t("取消等待", "Cancel"), "x", func() { a.cancel(); a.redraw() }))
	} else if a.session != nil && (a.page == "data" || a.page == "nodes") {
		bar = bar.WithChildren(tool(t("刷新", "Refresh"), "refresh-cw", a.refresh))
	}
	if a.page == "data" && a.result != nil && a.result.Item != nil && !a.narrow {
		bar = bar.WithChildren(tool(t("详情", "Details"), "panel-right", func() { a.hideDetails = !a.hideDetails; a.redraw() }))
	}
	return bar.Padding(8, 17).Height(f.Px(54)).NoShrink()
}

const footerHeight = 42

func (a *state) statusBar() element {
	status := label(a.status).Grow(1).Basis(f.Px(0)).WithTooltip(a.status)
	if a.failed {
		status = status.Color(f.RGB(0xde6243))
	}
	connection := a.tr("未连接", "Disconnected")
	fill := f.Solid(f.ColorMutedForeground)
	if a.session != nil {
		p := a.session.Profile
		connection = a.tr("已连接", "Connected")
		if p.ReadOnly {
			connection = a.tr("只读", "Read only")
		}
		connection += "   ·   " + p.Title() + "   ·   " + p.Hash
		fill = f.Solid(f.RGB(0x159661))
	}
	dot := f.FlexColumn().Size(8, 8).Radius(4).Background(fill).NoShrink()
	return row(status, dot, label(connection).WithTooltip(connection).MaxWidth(f.Percent(52))).
		ID("status-bar").Padding(0, 19).Height(f.Px(footerHeight)).NoShrink().Background(f.Solid(f.ColorMuted))
}

func (a *state) sidebar() element {
	logo := f.NewImage(f.ImageProps{Image: a.logo}).Size(20, 20)
	badge := f.FlexColumn(logo).Center().Size(26, 26).NoShrink().Background(f.Solid(f.RGB(0xffffff))).Radius(8)
	items := []element{
		row(badge, title("Memcached").FontSize(16)).Gap(3).Padding(8, 0, 8, 7),
		a.connectionMenu(),
		rule().Margin(10, 0),
	}
	var footer element
	for _, item := range a.sections() {
		settings := item.page == "settings"
		button := tab(item.title, item.icon, a.section() == item.page, func() { a.navigate(item.page) })
		itemButton := listButton(button).ID("nav-" + item.page)
		if settings {
			footer = f.FlexColumn(itemButton).Padding(0, 13).Justify(f.JustifyCenter).Height(f.Px(footerHeight)).NoShrink().ID("side-footer")
		} else {
			items = append(items, itemButton.Disabled(a.session == nil))
		}
	}
	return f.FlexColumn(col(items...).Padding(12, 13).Gap(6).Grow(1), rule(), footer).Background(f.Solid(f.ColorSidebar))
}

func (a *state) confirmation() element {
	c := a.confirm
	children := []element{row(symbol("triangle-alert", 22), title(c.title)), txt(c.body)}
	if c.token != "" {
		children = append(children, label(a.tr("输入连接名以确认", "Type connection name to confirm")+"  ·  "+c.token), field("Confirm", "", &a.input))
	}
	if c.mismatch {
		children = append(children, txt(a.tr("连接名不匹配，请核对后重试。", "Connection name does not match.")).Color(f.RGB(0xde6243)))
	}
	options := row()
	if c.canSave {
		options = options.WithChildren(action(a.tr("返回保存", "Review & save"), "save", func() { a.confirm = nil; a.saveDraft() }))
	}
	children = append(children, options.WithChildren(space(), btn(a.tr("取消", "Cancel"), "", func() { a.confirm = nil; a.redraw() }).ID("cancel"),
		button(a.tr("确认", "Confirm"), "check", f.Destructive, func() {
			if a.input != c.token && c.token != "" {
				c.mismatch = true
				a.redraw()
				return
			}
			a.confirm = nil
			c.proceed()
			a.redraw()
		})))
	return f.FlexColumn(col(children...).Gap(18).Width(f.Px(540)).Padding(26).Background(f.Solid(f.ColorCard)).Border(1, f.Solid(f.ColorBorder)).Radius(14)).Center().Background(f.Solid(f.ColorMuted))
}

func (a *state) installMenu() {
	app := a.app
	menu := app.NewMenu()
	if runtime.GOOS == "darwin" {
		menu.AddRole(application.AppMenu)
	}
	menu.AddRole(application.FileMenu)
	menu.AddRole(application.EditMenu)
	navigate := menu.AddSubmenu(a.tr("前往", "Go"))
	for _, item := range a.sections() {
		navigate.Add(item.title).OnClick(func(*application.Context) {
			a.ui.Post(func() {
				if a.confirm == nil {
					a.navigate(item.page)
				}
			})
		})
	}
	menu.AddRole(application.WindowMenu)
	app.Menu.Set(menu)
}
