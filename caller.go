package quartz

import (
	"runtime"
	"strings"
)

// callerFunc returns the name of the function skip frames above the caller of the function that
// calls callerFunc, as runtime.Frame.Function reports it, or the empty string if there is none.
// Inlined calls count as frames. Wrappers, such as those of promoted methods, do not.
func callerFunc(skip int) string {
	var pc [1]uintptr
	// Skip runtime.Callers, callerFunc, and the function that calls callerFunc.
	if runtime.Callers(skip+3, pc[:]) == 0 {
		return ""
	}
	f, _ := runtime.CallersFrames(pc[:]).Next()
	return f.Function
}

// callerInPackage returns the first frame whose function is in package pkg, as funcPackage reports
// it, starting skip frames above the caller of the function that calls callerInPackage, and whether
// there is one. Inlined calls count as frames.
func callerInPackage(skip int, pkg string) (runtime.Frame, bool) {
	var pcs [64]uintptr
	// Skip runtime.Callers, callerInPackage, and the function that calls callerInPackage.
	frames := runtime.CallersFrames(pcs[:runtime.Callers(skip+3, pcs[:])])
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		if funcPackage(f.Function) == pkg {
			return f, true
		}
	}
	return runtime.Frame{}, false
}

// funcPackage returns the import path of the package that defines fn, a name from callerFunc, or
// the empty string if fn has none. An external test package foo_test counts as package foo. The
// linker escapes dots in the last path element, so the first dot after the last slash ends the
// path.
func funcPackage(fn string) string {
	slash := strings.LastIndexByte(fn, '/')
	dot := strings.IndexByte(fn[slash+1:], '.')
	if dot < 0 {
		return ""
	}
	return strings.TrimSuffix(fn[:slash+1+dot], "_test")
}

// quartzPkgPrefix begins the name of each function in package quartz, as callerFunc reports it, and
// of none in quartz_test.
var quartzPkgPrefix = func() string {
	var pc [1]uintptr
	runtime.Callers(1, pc[:])
	f, _ := runtime.CallersFrames(pc[:]).Next()
	return funcPackage(f.Function) + "."
}()
