package notewm

import "time"

// timeNow 单独抽出来，便于测试里需要时替换（当前不需要，保持简单）。
func timeNow() int64 { return time.Now().Unix() }
