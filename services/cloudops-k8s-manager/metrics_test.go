package main

import "testing"

// 这些测试锁定 k8s quantity 解析语义。
// 背景：metrics.k8s.io 返回的 usage 是 quantity 字符串，格式有 n/u/m/Ki/Mi/裸字节等多种；
// 解析错了会在面板上显示「CPU 用量 0」这种比没有更糟的结果。

func TestParseCPU(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", 0},
		{"500m", 500},
		{"2", 2000},
		{"0.5", 500},
		{"0.05", 50},
		{"387846157n", 387}, // 实测 master-01 的值
		{"123456u", 123},
		{"8", 8000},
	}
	for _, c := range cases {
		if got := parseCPU(c.in); got != c.want {
			t.Errorf("parseCPU(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestParseBytes(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", 0},
		{"4288084Ki", 4288084 * 1024},
		{"128Mi", 128 << 20},
		{"2Gi", 2 << 30},
		{"1Ti", 1 << 40},
		{"100M", 100_000_000},
		{"1024", 1024},
		{"0", 0},
	}
	for _, c := range cases {
		if got := parseBytes(c.in); got != c.want {
			t.Errorf("parseBytes(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestPct(t *testing.T) {
	cases := []struct {
		used, total int64
		want        float64
	}{
		{0, 0, 0},     // 除零保护
		{0, 100, 0},
		{50, 100, 50},
		{1, 3, 33.3}, // 一位小数
		{2, 3, 66.7},
		{100, 100, 100},
	}
	for _, c := range cases {
		if got := pct(c.used, c.total); got != c.want {
			t.Errorf("pct(%d,%d) = %v, want %v", c.used, c.total, got, c.want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0B"},
		{512, "512B"},
		{2048, "2Ki"},
		{5 << 20, "5Mi"},
		{3 << 30, "3.00Gi"},
		{2 << 40, "2.00Ti"},
	}
	for _, c := range cases {
		if got := humanBytes(c.in); got != c.want {
			t.Errorf("humanBytes(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHumanMilliCPU(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0m"},
		{387, "387m"},
		{999, "999m"},
		{1000, "1.00"},
		{2500, "2.50"},
	}
	for _, c := range cases {
		if got := humanMilliCPU(c.in); got != c.want {
			t.Errorf("humanMilliCPU(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}
