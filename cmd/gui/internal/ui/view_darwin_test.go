package ui

import (
	"testing"

	"github.com/ebitengine/purego/objc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Recreate AppKit adding a subclass to a view that uses objc.SendSuper.
// These test-only classes don't require a running NSApplication or two screens.
func TestNativeViewSuperDispatch(t *testing.T) {
	register := func(parent objc.Class, methods ...objc.MethodDef) objc.Class {
		t.Helper()
		name := "MemcachedViewTest" + uuid.New().String()
		class, err := objc.RegisterClass(name, parent, nil, nil, methods)
		require.NoError(t, err)
		return class
	}
	backing := objc.RegisterName("viewDidChangeBackingProperties")
	resize := objc.RegisterName("setFrameSize:")
	focus := objc.RegisterName("accessibilityFocusedUIElement")
	type counts struct{ backing, resize, focus int }
	var base, handler counts
	var got viewSize
	parent := register(objc.GetClass("NSObject"),
		objc.MethodDef{Cmd: backing, Fn: func(objc.ID, objc.SEL) { base.backing++ }},
		objc.MethodDef{Cmd: resize, Fn: func(_ objc.ID, _ objc.SEL, size viewSize) {
			base.resize++
			got = size
		}},
		objc.MethodDef{Cmd: focus, Fn: func(self objc.ID, _ objc.SEL) objc.ID {
			base.focus++
			return self
		}},
	)
	// Bound the fake Wails handlers so a regression fails without overflowing.
	view := register(parent,
		objc.MethodDef{Cmd: backing, Fn: func(self objc.ID, cmd objc.SEL) {
			handler.backing++
			if handler.backing == 1 {
				objc.SendSuper[struct{}](self, cmd)
			}
		}},
		objc.MethodDef{Cmd: resize, Fn: func(self objc.ID, cmd objc.SEL, size viewSize) {
			handler.resize++
			if handler.resize == 1 {
				objc.SendSuper[struct{}](self, cmd, size)
			}
		}},
		objc.MethodDef{Cmd: focus, Fn: func(self objc.ID, cmd objc.SEL) objc.ID {
			handler.focus++
			if handler.focus == 1 {
				return objc.SendSuper[objc.ID](self, cmd)
			}
			return 0
		}},
	)
	guardViewMethods(view)
	for _, class := range []objc.Class{view, register(view)} {
		obj := objc.ID(class).Send(objc.RegisterName("new"))
		require.NotZero(t, obj)
		defer obj.Send(objc.RegisterName("release"))
		for i := range 2 {
			base, handler = counts{}, counts{}
			want := viewSize{Width: 913.5 + float64(i), Height: 680}
			objc.Send[struct{}](obj, backing)
			objc.Send[struct{}](obj, resize, want)
			focused := objc.Send[objc.ID](obj, focus)
			require.Equal(t, counts{1, 1, 1}, handler)
			require.Equal(t, handler, base)
			require.Equal(t, want, got)
			require.Equal(t, obj, focused)
		}
	}
}
