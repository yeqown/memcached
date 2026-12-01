package resolver

import (
	"reflect"
)

func testIsEmpty(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		return rv.Len() == 0
	case reflect.Pointer, reflect.Interface:
		return rv.IsNil()
	default:
		return reflect.DeepEqual(v, reflect.Zero(rv.Type()).Interface())
	}
}

func testIsZero(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return reflect.DeepEqual(v, reflect.Zero(rv.Type()).Interface())
}

func testEqualValues(got, want any) bool {
	if reflect.DeepEqual(got, want) {
		return true
	}
	gv := reflect.ValueOf(got)
	wv := reflect.ValueOf(want)
	if !gv.IsValid() || !wv.IsValid() {
		return false
	}
	if gv.Type().ConvertibleTo(wv.Type()) {
		return reflect.DeepEqual(gv.Convert(wv.Type()).Interface(), want)
	}
	if wv.Type().ConvertibleTo(gv.Type()) {
		return reflect.DeepEqual(got, wv.Convert(gv.Type()).Interface())
	}
	return false
}
