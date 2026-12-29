package ui

import (
	"log"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// Wails 3.2.0 calls objc.SendSuper from these three NSView overrides.
// SendSuper starts at the receiver's dynamic class. AppKit may add a
// subclass (notably during display changes), so the super lookup can
// find the Wails implementation again instead of reaching NSView.
//
// Install at WithView, after Wails registers its view and before the
// first frame. Only wrap methods owned by the app's FluidUI view.
// Remove once Wails dispatches super relative to the defining class.
var prepareNativeView = sync.OnceFunc(func() {
	view := objc.GetClass("FluidUIWailsContentView")
	if view == 0 || view.SuperClass() != objc.GetClass("NSView") {
		log.Print("FluidUI view class changed, skipping macOS compatibility hooks")
		return
	}
	guardViewMethods(view)
})

type viewSize struct{ Width, Height float64 }

func guardViewMethods(view objc.Class) {
	guardViewMethod(view, "viewDidChangeBackingProperties", func(call, parent func(objc.ID, objc.SEL)) any {
		var active sync.Map
		return func(self objc.ID, cmd objc.SEL) {
			if _, nested := active.LoadOrStore(self, true); nested {
				parent(self, cmd)
				return
			}
			defer active.Delete(self)
			call(self, cmd)
		}
	})
	guardViewMethod(view, "setFrameSize:", func(call, parent func(objc.ID, objc.SEL, viewSize)) any {
		var active sync.Map
		return func(self objc.ID, cmd objc.SEL, value viewSize) {
			if _, nested := active.LoadOrStore(self, true); nested {
				parent(self, cmd, value)
				return
			}
			defer active.Delete(self)
			call(self, cmd, value)
		}
	})
	guardViewMethod(view, "accessibilityFocusedUIElement", func(call, parent func(objc.ID, objc.SEL) objc.ID) any {
		var active sync.Map
		return func(self objc.ID, cmd objc.SEL) objc.ID {
			if _, nested := active.LoadOrStore(self, true); nested {
				return parent(self, cmd)
			}
			defer active.Delete(self)
			return call(self, cmd)
		}
	})
}

// Keep the Wails handler on the first call, including Metal updates and
// accessibility. A recursive super call goes directly to the parent IMP.
func guardViewMethod[T any](view objc.Class, name string, wrap func(T, T) any) {
	var method func(objc.Class, objc.SEL) uintptr
	var implementation func(uintptr) uintptr
	var install func(uintptr, objc.IMP) objc.IMP
	purego.RegisterLibFunc(&method, purego.RTLD_DEFAULT, "class_getInstanceMethod")
	purego.RegisterLibFunc(&implementation, purego.RTLD_DEFAULT, "method_getImplementation")
	purego.RegisterLibFunc(&install, purego.RTLD_DEFAULT, "method_setImplementation")
	sel := objc.RegisterName(name)
	own, base := method(view, sel), method(view.SuperClass(), sel)
	if own == 0 || base == 0 || own == base {
		log.Printf("FluidUI view override unavailable: %s", name)
		return
	}
	var original, parent T
	purego.RegisterFunc(&original, implementation(own))
	purego.RegisterFunc(&parent, implementation(base))
	install(own, objc.NewIMP(wrap(original, parent)))
}
