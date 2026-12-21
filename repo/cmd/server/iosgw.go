//go:build iosgw

package main

/*
#include <stdlib.h>
*/
import "C"

// WbStart 启动内嵌网关（阻塞直到服务退出）。由 iOS 端在后台线程调用。
//
//export WbStart
func WbStart(cfgPath *C.char) C.int {
	runServer(C.GoString(cfgPath))
	return 0
}
