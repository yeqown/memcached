package ui

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	f "github.com/wailsapp/wails/v3/pkg/fluidui"
	mc "github.com/yeqown/memcached"

	"memcached-gui/service"
)

func mount(t *testing.T, a *state) func() {
	t.Helper()
	model := f.NewUI()
	a.ui = model
	model.OnActionError = func(e *f.ActionError) bool { t.Error(e); return true }
	require.NoError(t, model.AddTree(a.root()))
	frame := func() {
		for range 5 {
			model.Flush()
		}
		require.NoError(t, model.Layout(f.Rect{W: 1280, H: 800}))
		_, ok := model.Lookup("screen")
		require.True(t, ok)
	}
	frame()
	return frame
}
func TestNavigation(t *testing.T) {
	a := newState(t.TempDir())
	frame := mount(t, a)
	a.navigate("general")
	frame()
	a.navigate("font-license")
	frame()
	require.Equal(t, "font-license", a.page)
	a.shortcut("Escape")
	frame()
	require.Equal(t, "general", a.page)
	require.NoError(t, a.ui.OpenMenu("connections"))
	a.ui.KeyDown(f.KeyEnter, false)
	a.ui.KeyUp(f.KeyEnter, false)
	frame()
	require.Equal(t, "settings", a.page)
	require.Equal(t, "name", a.ui.Focused())
	a.ui.TextInput("test")
	require.Equal(t, "test", a.profile.Name)
	a.advanced = true
	a.redraw()
	frame()
	a.hideSide = true
	a.redraw()
	frame()
	a.ask("Delete", "Confirm action", "test", func() { t.Fatal("confirmed without user input") })
	frame()
	a.shortcut("Escape")
	frame()
	require.Nil(t, a.confirm)
	a.shortcut("CmdOrCtrl+L")
	frame()
}

func TestSidebarAndStatus(t *testing.T) {
	a := newState(t.TempDir())
	a.cfg.Language = "zh"
	a.cfg.Sidebar = 16
	a.profile.Name = "测试连接"
	a.profile.Pins = []string{"pinned:key"}
	a.cfg.Profiles = []service.Profile{a.profile}
	a.history[a.profile.ID] = []string{"recent:key"}
	a.session = &service.Session{Profile: a.profile}
	a.page = "data"
	frame := mount(t, a)
	for _, width := range []float64{1280, 1000} {
		require.NoError(t, a.ui.Layout(f.Rect{W: width, H: 620}))
		menu, ok := a.ui.Lookup("connections")
		require.True(t, ok)
		require.Equal(t, f.DropdownKind, menu.Kind)
		require.Equal(t, a.profile.Title(), menu.Text)
		require.Len(t, menu.Options, 3)
		require.Equal(t, "profile:"+a.profile.ID, menu.Options[0].Value)
		require.Equal(t, "new", menu.Options[2].Value)
		side, _ := a.ui.Bounds("side")
		status, _ := a.ui.Bounds("status-bar")
		footer, ok := a.ui.Bounds("side-footer")
		require.True(t, ok)
		require.Equal(t, status.Y, footer.Y)
		require.Equal(t, status.H, footer.H)
		require.EqualValues(t, footerHeight, footer.H)
		var buttons []string
		for _, n := range a.ui.AccessibilityTree() {
			w, ok := a.ui.Lookup(n.WidgetID)
			if !ok || w.Kind != f.ButtonKind {
				continue
			}
			if n.Bounds.X < side.X+side.W {
				require.InDelta(t, menu.Bounds.X, n.Bounds.X, 0.5, w.Text)
				require.True(t, w.LabelStart, w.Text)
				require.EqualValues(t, listInset, w.Flex.Padding.Left, w.Text)
				buttons = append(buttons, w.Text)
			} else {
				require.Less(t, n.Bounds.Y, status.Y, "status bar must not contain buttons")
			}
		}
		require.Equal(t, []string{"查询", "服务器监控", "设置"}, buttons)
	}
	a.hideSide = true
	a.redraw()
	frame()
	require.NoError(t, a.ui.OpenMenu("connections"))
}

func TestSwitchToAuthenticatedProfile(t *testing.T) {
	a := newState(t.TempDir())
	auth := service.DefaultProfile()
	auth.Name, auth.Auth, auth.User = "test", "Text", "user"
	a.cfg.Profiles = []service.Profile{a.profile, auth}
	original := &service.Session{Profile: a.profile}
	a.session = original
	a.page = "edit"
	a.draft = draft{op: "set", key: "test", value: "draft"}
	a.dirty.Store(true)
	frame := mount(t, a)
	a.selectConnection("profile:" + auth.ID)
	frame()
	require.NotNil(t, a.confirm)
	a.shortcut("Escape")
	frame()
	require.Equal(t, "draft", a.draft.value)
	require.Same(t, original, a.session)
	a.dirty.Store(false)
	a.selectConnection("profile:" + auth.ID)
	frame()
	require.Same(t, original, a.session)
	require.Equal(t, "settings", a.page)
	require.Equal(t, auth.ID, a.profile.ID)
	require.Equal(t, "password", a.ui.Focused())
}

func TestConnectionMenuSwitch(t *testing.T) {
	addr := os.Getenv("MEMCACHED_TEST_ADDR")
	if addr == "" {
		t.Skip("provide a dedicated daemon")
	}
	a := newState(t.TempDir())
	first, second, bad := service.DefaultProfile(), service.DefaultProfile(), service.DefaultProfile()
	first.Name, first.Target = "first", addr
	second.Name, second.Target, second.ReadOnly = "second", addr, true
	bad.Name, bad.Target = "invalid", ""
	a.cfg.Profiles = []service.Profile{first, bad, second}
	frame := mount(t, a)
	selectProfile := func(profile service.Profile) {
		t.Helper()
		require.NoError(t, a.ui.OpenMenu("connections"))
		a.ui.CloseSelect()
		a.ui.Dispatch(f.Event{ID: "connections", Type: f.Click, Value: "profile:" + profile.ID})
		require.Eventually(t, func() bool { frame(); return !a.busy }, 10*time.Second, time.Millisecond)
	}
	t.Cleanup(func() {
		if a.session != nil {
			a.session.Close()
		}
	})
	selectProfile(first)
	require.NotNil(t, a.session, a.status)
	require.Equal(t, "data", a.page)
	original := a.session
	a.key = "current-key"
	selectProfile(bad)
	require.True(t, a.failed)
	require.Same(t, original, a.session)
	require.Equal(t, first.ID, a.cfg.Active)
	require.Equal(t, "current-key", a.key)
	selectProfile(second)
	require.Equal(t, second.ID, a.session.Profile.ID)
	require.Equal(t, second.ID, a.cfg.Active)
	require.Empty(t, a.key)
	require.Equal(t, "key", a.ui.Focused())
}

func TestEditActions(t *testing.T) {
	a := newState(t.TempDir())
	a.page = "data"
	a.session = &service.Session{Profile: a.profile}
	a.result = &service.Result{Key: "cached", Item: &mc.MetaItem{CAS: 1}}
	frame := mount(t, a)
	edit, ok := a.ui.Lookup("edit-cas")
	require.True(t, ok)
	require.True(t, edit.Disabled, "the result has no usable CAS token")
	require.NoError(t, a.ui.OpenMenu("edit-more"))
	a.ui.KeyDown(f.KeyEnter, false)
	a.ui.KeyUp(f.KeyEnter, false)
	frame()
	require.Equal(t, "set", a.draft.op)
	require.Equal(t, "cached", a.draft.key)

	a.session.Profile.ReadOnly = true
	a.result.HasCAS = true
	a.navigate("data")
	frame()
	edit, ok = a.ui.Lookup("edit-cas")
	require.True(t, ok)
	require.True(t, edit.Disabled)
	more, ok := a.ui.Lookup("edit-more")
	require.True(t, ok)
	require.True(t, more.Disabled)
	for _, opt := range more.Options {
		require.NotEqual(t, "meta", opt.Value)
	}
}

func TestMetrics(t *testing.T) {
	now := time.Now()
	h := []service.Sample{{At: now, Stats: &mc.Statistic{GetHits: 45, GetMisses: 3}}, {At: now.Add(5 * time.Second), Stats: &mc.Statistic{GetHits: 54, GetMisses: 4}}}
	value, ok := measure(h, 0)
	require.True(t, ok)
	require.Equal(t, 90.0, value)
	value, ok = measure(h, 1)
	require.True(t, ok)
	require.Equal(t, 2.0, value)
	h[1].Stats.PID = 1
	_, ok = measure(h, 0)
	require.False(t, ok)
}
func TestDesktopWorkflow(t *testing.T) {
	addr := os.Getenv("MEMCACHED_TEST_ADDR")
	if addr == "" {
		t.Skip("provide a dedicated daemon")
	}
	a := newState(t.TempDir())
	a.profile.Name = "test"
	a.profile.Target = addr
	frame := mount(t, a)
	wait := func() {
		require.Eventually(t, func() bool { frame(); return !a.busy }, 10*time.Second, time.Millisecond)
	}
	a.connect(false)
	wait()
	require.NotNil(t, a.session, a.status)
	defer a.session.Close()
	require.Equal(t, "key", a.ui.Focused())
	key := "ui-" + uuid.NewString()
	defer a.session.Execute(context.Background(), service.Request{Op: "delete", Key: key})
	a.ui.TextInput(key)
	require.Equal(t, key, a.key)
	a.ui.KeyDown(f.KeyEnter, false)
	a.ui.KeyUp(f.KeyEnter, false)
	wait()
	require.NotNil(t, a.result)
	require.ErrorIs(t, a.result.Err, mc.ErrNotFound)
	a.startEdit("add")
	frame()
	a.draft.value = "hello"
	a.draft.ttl = "180"
	execute := func() {
		a.shortcut("CmdOrCtrl+S")
		frame()
		require.NotNil(t, a.confirm, a.status)
		c := a.confirm
		a.confirm = nil
		c.proceed()
		wait()
	}
	execute()
	require.NotNil(t, a.result.Item, a.status)
	require.Equal(t, "hello", string(a.result.Item.Value))
	a.shortcut("CmdOrCtrl+F")
	frame()
	require.Equal(t, "search", a.ui.Focused())
	a.pin(key)
	frame()
	require.Equal(t, []string{key}, a.pins())
	require.Len(t, a.suggestions("ui-"), 1)
	edit, ok := a.ui.Lookup("edit-cas")
	require.True(t, ok)
	more, ok := a.ui.Lookup("edit-more")
	require.True(t, ok)
	require.Equal(t, edit.Parent, more.Parent)
	require.NoError(t, a.ui.OpenMenu("edit-more"))
	a.ui.CloseSelect()
	a.ui.Dispatch(f.Event{ID: "edit-cas", Type: f.Click})
	frame()
	require.Equal(t, "cas", a.draft.op)
	require.Equal(t, "edit-value", a.ui.Focused())
	a.draft.value = "draft"
	r := a.session.Execute(t.Context(), service.Request{Op: "set", Key: key, TTL: "90", Value: []byte("other")})
	require.NoError(t, r.Err)
	execute()
	require.True(t, a.draft.conflict)
	require.Equal(t, "draft", a.draft.value)
	require.Equal(t, "other", string(a.draft.latest.Item.Value))
	a.compareDraft()
	wait()
	require.NotNil(t, a.draft.diff)
	require.Equal(t, 1, a.draft.diff.Insertions)
	require.Equal(t, 1, a.draft.diff.Deletions)
	a.navigate("settings")
	frame()
	require.NotNil(t, a.confirm)
	a.shortcut("Escape")
	frame()
	require.Equal(t, "draft", a.draft.value)
	a.dirty.Store(false)
	a.key = ""
	a.navigate("data")
	frame()
	a.ui.TextInput(key)
	a.ui.KeyDown(f.KeyEnter, true)
	a.ui.KeyUp(f.KeyEnter, true)
	require.False(t, a.busy)
	require.Equal(t, key+"\n", a.key)
	a.ui.TextInput(key + "\r\nmissing-" + key)
	frame()
	box, _ := a.ui.Bounds("key")
	require.Greater(t, box.H, 55.0)
	a.ui.KeyDown(f.KeyEnter, false)
	a.ui.KeyUp(f.KeyEnter, false)
	wait()
	require.Equal(t, "data", a.page)
	require.Nil(t, a.result)
	require.Len(t, a.results, 3, a.status)
	require.Equal(t, key, a.results[1].Key)
	require.ErrorIs(t, a.results[2].Err, mc.ErrNotFound)
	_, ok = a.ui.Lookup("query-results")
	require.True(t, ok)
	require.NoError(t, a.ui.Focus("query-results::rows"))
	a.ui.KeyDown(f.KeyEnter, false)
	a.ui.KeyUp(f.KeyEnter, false)
	wait()
	require.NotNil(t, a.result)
	require.Empty(t, a.results)
	require.Empty(t, a.batchQuery)
	require.Equal(t, key, a.result.Key)
	a.navigate("nodes")
	wait()
	_, ok = a.ui.Lookup("node-chart")
	require.True(t, ok)
	// The test key can be on any member of a multi-node test cluster.
	a.browser.node = a.result.Node
	a.ui.Dispatch(f.Event{ID: "browse-tab", Type: f.Click})
	frame()
	require.Equal(t, "browse", a.page)
	require.False(t, a.browser.scanned)
	a.ui.Dispatch(f.Event{ID: "scan-keys", Type: f.Click})
	wait()
	require.True(t, a.browser.scanned)
	require.False(t, a.failed, a.status)
	require.NotEmpty(t, a.browser.keys)
	var found bool
	for _, k := range a.browser.keys {
		if k.key == key {
			require.NotEmpty(t, k.size)
			found = true
		}
	}
	require.True(t, found)
	a.shortcut("CmdOrCtrl+F")
	require.Equal(t, "key-filter", a.ui.Focused())
	a.ui.TextInput(key)
	frame()
	require.Equal(t, key, a.browser.filter)
	a.shortcut("Escape")
	wait()
	require.Equal(t, "nodes", a.page)
	a.navigate("browse")
	frame()
	require.Equal(t, key, a.browser.filter)
	grid, ok := a.ui.Lookup("key-table")
	require.True(t, ok)
	require.Equal(t, 1, grid.StateProvider.(*f.DataGrid).State().Matching)
	list, ok := a.ui.Bounds("key-table::rows")
	require.True(t, ok)
	x, y := list.X+30, list.Y+10
	a.ui.PointerMove(x, y)
	a.ui.PointerDown(x, y)
	a.ui.PointerUp(x, y)
	frame()
	read, ok := a.ui.Lookup("read-dump-key")
	require.True(t, ok)
	require.False(t, read.Disabled)
	a.ui.Dispatch(f.Event{ID: "read-dump-key", Type: f.Click})
	wait()
	require.Equal(t, "data", a.page)
	require.Equal(t, key, a.result.Key)
	require.Equal(t, a.browser.node, a.result.Node)
	require.Equal(t, "other", string(a.result.Item.Value))
	a.navigate("browse")
	frame()
	require.NoError(t, a.ui.OpenSelect("scan-mode"))
	a.ui.KeyDown(f.KeyDown, false)
	a.ui.KeyUp(f.KeyDown, false)
	a.ui.KeyDown(f.KeyEnter, false)
	a.ui.KeyUp(f.KeyEnter, false)
	frame()
	require.True(t, a.browser.namesOnly)
	require.Empty(t, a.browser.keys)
	require.Empty(t, a.browser.filter)
	require.False(t, a.browser.scanned)
}

func TestJSONTree(t *testing.T) {
	raw := []byte(`{"a":10000000000000000001,"a":[false,{}]}`)
	nodes, ok := jsonTree(raw)
	require.True(t, ok)
	require.Len(t, nodes, 5)
	require.Equal(t, nodes[1].Text, nodes[2].Text)
	require.NotEqual(t, nodes[1].ID, nodes[2].ID)
	require.Equal(t, "10000000000000000001", nodes[1].Detail)
	require.Equal(t, nodes[2].ID, nodes[4].Parent)
	for _, invalid := range []string{"", "{}[]", "[1", "null false"} {
		_, ok = jsonTree([]byte(invalid))
		require.False(t, ok)
	}
}

func TestBatchBeforeFirstLayout(t *testing.T) {
	a := newState(t.TempDir())
	a.page = "data"
	a.session = &service.Session{Profile: a.profile}
	a.narrow = true
	a.results = []service.Result{{Key: "missing", Err: mc.ErrNotFound}}
	a.ui = f.NewUI()
	require.NoError(t, a.ui.AddTree(a.root()))
	require.NotEmpty(t, a.ui.AccessibilityTree())
	require.NoError(t, a.ui.Layout(f.Rect{W: 920, H: 640}))
	require.NotEmpty(t, a.ui.AccessibilityTree())
}

func TestQueryKeys(t *testing.T) {
	require.Equal(t, []string{"a:b", "a,b", "a,b", " a ", "b"}, queryKeys("\na:b\r\na,b\na,b\n a \r\rb\n"))
	require.Empty(t, queryKeys("\r\n"))
}

func TestDumpKeys(t *testing.T) {
	k, ok := parseDumpKey("key=a%3A1+2 exp=-1 la=123 cas=18446744073709551615 fetch=yes cls=1 size=124 flags=0")
	require.True(t, ok)
	require.Equal(t, dumpKey{"a:1+2", "124", "-1", "123", "yes", "1", "18446744073709551615", "0"}, k)
	k, ok = parseDumpKey("mg foo%3Abar")
	require.True(t, ok)
	require.Equal(t, "foo%3Abar", k.key)
	for _, s := range []string{"key=bad%20key", "key=%00", "key=%ff", "key=%xx", "mg YQ== b", "mg ", "", "ERROR"} {
		_, ok := parseDumpKey(s)
		require.False(t, ok, s)
	}
}

func TestSharedChart(t *testing.T) {
	a := newState(t.TempDir())
	now := time.Now()
	for _, addr := range []string{"first", "second"} {
		for _, sec := range []int{-400, -35, -30, -25, -5, 0} {
			m := service.Sample{Member: service.Member{Address: addr}, At: now.Add(time.Duration(sec) * time.Second), Stats: &mc.Statistic{Bytes: 2 << 20}}
			if addr == "second" {
				m.Stats.Bytes *= 2
				m.At = m.At.Add(time.Millisecond)
				if sec == -30 {
					m.Stats = nil
				}
			}
			a.series[addr] = append(a.series[addr], m)
			if sec == 0 {
				a.samples = append(a.samples, m)
			}
		}
	}
	lines, start, end, peak := a.plot()
	require.Len(t, lines, 5)
	require.Equal(t, now.Add(-35*time.Second), start)
	require.Equal(t, now.Add(time.Millisecond), end)
	require.Equal(t, 4.0, peak)
	require.Len(t, lines[0].points, 3)
	require.Len(t, lines[2].points, 1)
	require.NotEqual(t, lines[0].color, lines[2].color)
	require.Equal(t, lines[2].color, lines[4].color)
	a.metric = 0
	lines, _, _, _ = a.plot()
	require.Empty(t, lines, "idle nodes have no hit rate")
}

func TestFocusOwner(t *testing.T) {
	a := newState(t.TempDir())
	frame := mount(t, a)
	a.focus = "name"
	a.restoreFocus()
	require.Equal(t, "settings", a.page)
	require.Equal(t, "name", a.ui.Focused())
	assertFocus := func() {
		frame()
		for _, n := range a.ui.AccessibilityTree() {
			if n.Focused && n.Actions&f.AccessibilityFocus != 0 {
				return
			}
		}
		t.Fatalf("missing accessible focus on %s (%s)", a.page, a.ui.Focused())
	}
	assertFocus()
	a.navigate("general")
	frame()
	require.Empty(t, a.ui.Focused(), "do not force focus to the sidebar")
	a.ask("confirm", "check", "", func() {})
	assertFocus()
	a.ui.Blur()
	a.restoreFocus()
	assertFocus()
}
