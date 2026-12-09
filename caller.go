package quartz

import (
	"runtime"
	"strings"
)

// callerFunc returns the function name skip frames above its caller's caller, or "". Inlined calls
// count as frames; generated wrappers for embedded types do not.
func callerFunc(skip int) string {
	var pc [1]uintptr
	if runtime.Callers(skip+3, pc[:]) == 0 {
		return ""
	}
	f, _ := runtime.CallersFrames(pc[:]).Next()
	return f.Function
}

// callerInPackage returns the first frame in pkg (per funcPackage), starting skip frames above its
// caller's caller.
func callerInPackage(skip int, pkg string) (runtime.Frame, bool) {
	var pcs [64]uintptr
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

// funcPackage returns the package import path of a runtime.Frame.Function name, normalizing
// foo_test to foo. The linker escapes dots in the final path element, so the first dot after the
// last slash ends the package path.
func funcPackage(fn string) string {
	slash := strings.LastIndexByte(fn, '/')
	dot := strings.IndexByte(fn[slash+1:], '.')
	if dot < 0 {
		return ""
	}
	return strings.TrimSuffix(fn[:slash+1+dot], "_test")
}

// quartzPkgPrefix matches functions in package quartz (and not quartz_test).
var quartzPkgPrefix = func() string {
	var pc [1]uintptr
	runtime.Callers(1, pc[:])
	f, _ := runtime.CallersFrames(pc[:]).Next()
	return funcPackage(f.Function) + "."
}()
