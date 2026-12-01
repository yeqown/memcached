package memcached

import (
	"reflect"
	"time"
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

func testElementsMatch(got, want any) bool {
	gv := reflect.ValueOf(got)
	wv := reflect.ValueOf(want)
	if gv.Kind() != reflect.Slice && gv.Kind() != reflect.Array {
		return false
	}
	if wv.Kind() != reflect.Slice && wv.Kind() != reflect.Array {
		return false
	}
	if gv.Len() != wv.Len() {
		return false
	}
	visited := make([]bool, wv.Len())
	for i := 0; i < gv.Len(); i++ {
		found := false
		for j := 0; j < wv.Len(); j++ {
			if visited[j] {
				continue
			}
			if reflect.DeepEqual(gv.Index(i).Interface(), wv.Index(j).Interface()) {
				visited[j] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func testWaitUntil(waitFor, tick time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(waitFor)
	for {
		if cond() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(tick)
	}
}
