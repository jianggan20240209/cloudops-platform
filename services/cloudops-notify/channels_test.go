package main

import (
	"testing"
	"time"
)

// newNotifierForTest 构造一个只装了通道的 notifier，避免加载真实限流/去重逻辑。
func newNotifierForTest() *notifier {
	return &notifier{
		channels:  map[string]*channel{},
		perMinute: 30,
		dedup:     map[string]time.Time{},
	}
}

func TestLoadChannels_NewEqualsFormat(t *testing.T) {
	n := newNotifierForTest()
	t.Setenv("NOTIFY_CHANNELS", "dingtalk=https://oapi.dingtalk.com/robot/send?access_token=a;slack=https://hooks.slack.com/services/T/B/X")
	n.loadChannels()

	if len(n.channels) != 2 {
		t.Fatalf("expected 2 channels, got %d (%v)", len(n.channels), n.channelNames())
	}
	if c, ok := n.channels["dingtalk"]; !ok || c.Kind != "dingtalk" {
		t.Fatalf("dingtalk channel wrong: %+v", c)
	}
	if c, ok := n.channels["slack"]; !ok || c.Kind != "slack" {
		t.Fatalf("slack channel wrong: %+v", c)
	}
}

// 回归测试：旧 Secret 里是 kind|name|url|enabled 管道格式，
// 早先的解析器把它整行当成 name=url，生成了名字里带 URL 和换行的假通道。
func TestLoadChannels_LegacyPipeFormat(t *testing.T) {
	n := newNotifierForTest()
	t.Setenv("NOTIFY_CHANNELS",
		"generic|lab-webhook|http://cloudops-gateway.cloudops-dev.svc.cluster.local/healthz|true\n"+
			"argocd|argo-alerts|http://cloudops-notify.cloudops-dev.svc.cluster.local/api/v1/notify/alert|true")
	n.loadChannels()

	if len(n.channels) != 2 {
		t.Fatalf("expected 2 channels, got %d (%v)", len(n.channels), n.channelNames())
	}
	c, ok := n.channels["lab-webhook"]
	if !ok {
		t.Fatalf("lab-webhook not parsed, got %v", n.channelNames())
	}
	if c.URL != "http://cloudops-gateway.cloudops-dev.svc.cluster.local/healthz" {
		t.Fatalf("lab-webhook URL = %q", c.URL)
	}
	if _, ok := n.channels["argo-alerts"]; !ok {
		t.Fatalf("argo-alerts not parsed, got %v", n.channelNames())
	}
	// 通道名里绝不能出现 URL 片段或换行
	for name := range n.channels {
		if len(name) > 40 || containsAny(name, "http", "\n", "|") {
			t.Fatalf("channel name looks corrupt: %q", name)
		}
	}
}

func TestLoadChannels_SkipsDisabledAndComments(t *testing.T) {
	n := newNotifierForTest()
	t.Setenv("NOTIFY_CHANNELS",
		"# 注释行\ngeneric|off|http://example.com/x|false\ngeneric|on|http://example.com/y|true")
	n.loadChannels()
	if _, ok := n.channels["off"]; ok {
		t.Fatal("disabled channel should be skipped")
	}
	if _, ok := n.channels["on"]; !ok {
		t.Fatalf("enabled channel missing, got %v", n.channelNames())
	}
	if len(n.channels) != 1 {
		t.Fatalf("expected 1 channel, got %d", len(n.channels))
	}
}

// 自环保护：指向 notify 自身的通道不能出现在 alert 广播目标里。
func TestResolveTargetsExcludingSelf(t *testing.T) {
	n := newNotifierForTest()
	n.channels["self"] = &channel{Name: "self", Kind: "generic",
		URL: "http://cloudops-notify.cloudops-dev.svc.cluster.local/api/v1/notify/alert"}
	n.channels["external"] = &channel{Name: "external", Kind: "generic",
		URL: "https://oapi.dingtalk.com/robot/send?access_token=x"}

	got := n.resolveTargetsExcludingSelf()
	if len(got) != 1 || got[0].Name != "external" {
		t.Fatalf("expected only external, got %v", namesOf(got))
	}
}

func TestResolveTargetsExcludingSelf_AllSelf(t *testing.T) {
	n := newNotifierForTest()
	n.channels["self"] = &channel{Name: "self", Kind: "generic",
		URL: "http://127.0.0.1:8080/api/v1/notify/alert"}
	if got := n.resolveTargetsExcludingSelf(); len(got) != 0 {
		t.Fatalf("expected empty, got %v", namesOf(got))
	}
}

func TestIsSelfURL(t *testing.T) {
	self := []string{"cloudops-notify", "cloudops-notify.cloudops-dev.svc.cluster.local", "127.0.0.1", "localhost"}
	cases := []struct {
		url  string
		want bool
	}{
		{"http://cloudops-notify.cloudops-dev.svc.cluster.local/api/v1/notify/alert", true},
		{"http://cloudops-notify:8080/x", true},
		{"http://127.0.0.1:8080/x", true},
		{"https://oapi.dingtalk.com/robot/send", false},
		{"http://cloudops-gateway.cloudops-dev.svc.cluster.local/healthz", false},
		{"not-a-url", false},
	}
	for _, c := range cases {
		if got := isSelfURL(c.url, self); got != c.want {
			t.Errorf("isSelfURL(%q) = %v, want %v", c.url, got, c.want)
		}
	}
}

func TestInferKind(t *testing.T) {
	cases := map[string]string{
		"https://oapi.dingtalk.com/robot/send":             "dingtalk",
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send": "wecom",
		"https://hooks.slack.com/services/T/B/X":           "slack",
		"https://open.feishu.cn/open-apis/bot/v2/hook/x":   "feishu",
		"http://example.com/hook":                          "generic",
	}
	for in, want := range cases {
		if got := inferKind(in); got != want {
			t.Errorf("inferKind(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---- 小工具 ----

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && len(s) >= len(sub) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}

func namesOf(cs []*channel) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}
