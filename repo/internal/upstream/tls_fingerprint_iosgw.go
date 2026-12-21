//go:build iosgw

package upstream

import (
	"context"
	"net"
)

// iOS 构建不引入 uTLS（体积/编译内存考虑），出站 TLS 回退标准库指纹。
func tlsFingerprintEnabled() bool { return false }

func newUTLSDialer(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return nil
}
