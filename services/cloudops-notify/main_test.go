package main

import "testing"

func TestCheckBizError(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // "" 表示判定为成功
	}{
		{"dingtalk ok", `{"errcode":0,"errmsg":"ok"}`, ""},
		{"dingtalk fail", `{"errcode":310000,"errmsg":"keywords not in content"}`, "errcode=310000"},
		{"wecom ok", `{"errcode":0,"errmsg":"ok"}`, ""},
		{"wecom fail", `{"errcode":93000,"errmsg":"invalid webhook"}`, "errcode=93000"},
		{"feishu ok", `{"code":0,"msg":"success"}`, ""},
		{"feishu fail", `{"code":19001,"msg":"param invalid"}`, "code=19001"},
		{"slack ok", `ok`, ""},
		{"slack ok json", `{"ok":true}`, ""},
		{"slack fail", `{"ok":false,"error":"channel_not_found"}`, "ok=false"},
		{"empty", ``, ""},
		{"non-json", `hello`, ""},
	}
	for _, c := range cases {
		got := checkBizError([]byte(c.body))
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: expected success, got %q", c.name, got)
			}
			continue
		}
		if got == "" {
			t.Errorf("%s: expected error containing %q, got success", c.name, c.want)
		}
	}
}

func TestToFloat(t *testing.T) {
	if v, ok := toFloat(float64(0)); !ok || v != 0 {
		t.Fatal("float64(0)")
	}
	if v, ok := toFloat("310000"); !ok || v != 310000 {
		t.Fatal("string number")
	}
	if _, ok := toFloat(nil); ok {
		t.Fatal("nil should not convert")
	}
}

func TestRedactURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://oapi.dingtalk.com/robot/send?access_token=abc", "https://oapi.dingtalk.com/<redacted>?<redacted>"},
		{"https://hooks.slack.com/services/T00/B00/XXXX", "https://hooks.slack.com/<redacted>"},
		{"https://example.com", "https://example.com"},
	}
	for _, c := range cases {
		if got := redactURL(c.in); got != c.want {
			t.Errorf("redactURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestChannelAllow_RateLimit(t *testing.T) {
	c := &channel{Name: "t", Kind: "generic", URL: "http://x"}
	// 允许 3 条/分钟
	for i := 0; i < 3; i++ {
		if !c.allow(3) {
			t.Fatalf("call %d should be allowed", i+1)
		}
	}
	if c.allow(3) {
		t.Fatal("4th call must be rate limited")
	}
}

func TestBuildPayload_Kinds(t *testing.T) {
	req := sendRequest{Title: "T", Text: "body", Level: "critical", Extra: map[string]string{"ns": "x"}}
	for _, kind := range []string{"dingtalk", "wecom", "feishu", "slack", "generic"} {
		out, err := buildPayload(kind, req)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if len(out) == 0 {
			t.Fatalf("%s: empty payload", kind)
		}
	}
	// 未知 kind 走 generic，不应报错
	if _, err := buildPayload("weird", req); err != nil {
		t.Fatalf("unknown kind should fall back to generic: %v", err)
	}
}
