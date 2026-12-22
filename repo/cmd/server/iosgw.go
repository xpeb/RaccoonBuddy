//go:build iosgw

package main

/*
#include <stdlib.h>
*/
import "C"

import "runtime/debug"

// WbStart 启动内嵌网关（阻塞直到服务退出）。由 iOS 端在后台线程调用。
//
//export WbStart
func WbStart(cfgPath *C.char) C.int {
	// iOS 内存受限：更积极的 GC 与软内存上限，降低网关常驻内存。
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(384 << 20)
	runServer(C.GoString(cfgPath))
	return 0
}
