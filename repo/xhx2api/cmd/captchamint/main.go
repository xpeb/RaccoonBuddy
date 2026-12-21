// 临时冒烟工具：在目标机器上真实跑一轮阿里云滑块，验证 Chrome + 验证码链路可用。
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/rsfree/xhx2api/internal/captcha"
	"github.com/rsfree/xhx2api/internal/upstream"
)

func main() {
	path := "/usr/bin/google-chrome"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	start := time.Now()
	p, err := captcha.Mint(ctx, captcha.Options{
		ChromePath: path,
		SceneID:    upstream.DailyClaimSceneID,
		Prefix:     upstream.DailyClaimPrefix,
		Timeout:    140 * time.Second,
	})
	if err != nil {
		fmt.Println("MINT FAILED:", err)
		os.Exit(1)
	}
	n := len(p)
	if n > 16 {
		n = 16
	}
	fmt.Printf("MINT OK len=%d head=%s elapsed=%s\n", len(p), p[:n], time.Since(start).Round(time.Millisecond))
}