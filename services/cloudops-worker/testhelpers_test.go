package main

import (
	"strconv"
	"time"
)

// 测试辅助：避免在 main_test.go 里散落 time.Now() 与 strconv.Itoa。
func timeNow() time.Time { return time.Now() }

func itoa(i int) string { return strconv.Itoa(i) }
