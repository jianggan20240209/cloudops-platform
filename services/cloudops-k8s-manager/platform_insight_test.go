// platform_insight_test.go —— 端点/策略/存储体检的纯逻辑测试
//
// 这些 handler 依赖真实集群 JSON，整体端到端要连 apiserver 才能测；
// 这里只测「会被算错、算错就会误报」的判定函数（实现在 platform_insight.go）：
//   · endpoints 状态机（ok / degraded / empty / external）
//   · Kyverno 策略 verdict（Enforce + fail = blocking-risk）
//   · Argo 应用 verdict（Degraded > Drift > Unknown）
//   · shortRev 截断
package main

import (
	"testing"
)

func TestClassifyEndpoint(t *testing.T) {
	cases := []struct {
		name        string
		svcType     string
		hasSelector bool
		ready       int
		notReady    int
		want        string
	}{
		{"正常有端点", "ClusterIP", true, 2, 0, "ok"},
		{"有端但部分未就绪", "ClusterIP", true, 1, 1, "degraded"},
		{"selector 在但端点空 → 一定 503", "ClusterIP", true, 0, 0, "empty"},
		{"无 selector 的手工端点", "ClusterIP", false, 0, 0, "external"},
		{"ExternalName", "ExternalName", false, 0, 0, "external"},
		{"无 selector 但有端点", "ClusterIP", false, 3, 0, "ok"},
	}
	for _, c := range cases {
		got, _ := classifyEndpoint(c.svcType, c.hasSelector, c.ready, c.notReady)
		if got != c.want {
			t.Errorf("%s: classifyEndpoint() = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestEndpointExemptionFor(t *testing.T) {
	cases := []struct {
		name      string
		namespace string
		svcName   string
		wantMatch bool
	}{
		// 应豁免：控制面 host 进程形态的 Service，selector 永远匹配不到 Pod
		{"controller-manager", "kube-system", "kube-prometheus-stack-kube-controller-manager", true},
		{"scheduler", "kube-system", "kube-prometheus-stack-kube-scheduler", true},
		{"etcd", "kube-system", "kube-prometheus-stack-kube-etcd", true},
		// 应豁免：Longhorn RWX share-manager 代理
		{"longhorn pvc 代理", "longhorn-system", "pvc-2f4f0aa7-a4c7-43ce-b67d-d1e73754b3f2", true},

		// 绝不能豁免：这些真空端点必须继续报出来
		{"真实业务空端点", "cloudops-dev", "cloudops-gateway", false},
		{"非 kube-system 下的同名", "production", "kube-prometheus-stack-kube-etcd", false},
		{"longhorn 别的 Service", "longhorn-system", "longhorn-backend", false},
		{"pvc- 前缀但不在 longhorn-system", "default", "pvc-fake", false},
	}
	for _, c := range cases {
		got := endpointExemptionFor(c.namespace, c.svcName)
		if (got != "") != c.wantMatch {
			t.Errorf("%s: endpointExemptionFor(%q, %q) = %q, wantMatch=%v",
				c.name, c.namespace, c.svcName, got, c.wantMatch)
		}
	}
}

// TestReservedKeepsRealEmptyReported 守住最关键的一条：
// 豁免只能吃掉结构性的空，真实业务空端点必须仍然是 empty。
func TestReservedKeepsRealEmptyReported(t *testing.T) {
	status, _ := classifyEndpoint("ClusterIP", true, 0, 0)
	if status != "empty" {
		t.Fatalf("前置假设失败：空端点应为 empty，得到 %q", status)
	}
	if endpointExemptionFor("cloudops-dev", "cloudops-gateway") != "" {
		t.Fatal("cloudops-dev/cloudops-gateway 被错误豁免，真实故障会漏报")
	}
}

func TestPolicyVerdict(t *testing.T) {
	cases := []struct {
		action string
		fails  int
		want   string
	}{
		{"Enforce", 0, "ok"},
		{"Audit", 0, "ok"},
		{"Audit", 3, "watch"},
		{"Enforce", 1, "blocking-risk"}, // 关键：Enforce + fail 会拦新 Pod
	}
	for _, c := range cases {
		if got := policyVerdict(c.action, c.fails); got != c.want {
			t.Errorf("policyVerdict(%q,%d) = %q, want %q", c.action, c.fails, got, c.want)
		}
	}
}

func TestArgoOverallVerdict(t *testing.T) {
	cases := []struct {
		degraded, drift, unknown int
		want                     string
	}{
		{0, 0, 0, "healthy"},
		{0, 1, 0, "review"},
		{0, 0, 2, "review"},
		{1, 0, 0, "degraded"},
		{1, 5, 5, "degraded"}, // Degraded 优先级最高
	}
	for _, c := range cases {
		if got := argoOverallVerdict(c.degraded, c.drift, c.unknown); got != c.want {
			t.Errorf("argoOverallVerdict(%d,%d,%d) = %q, want %q", c.degraded, c.drift, c.unknown, got, c.want)
		}
	}
}

func TestShortRev(t *testing.T) {
	if got := shortRev("0123456789abcdef0123456789abcdef01234567"); got != "0123456789ab" {
		t.Errorf("shortRev(40) = %q", got)
	}
	if got := shortRev("abc"); got != "abc" {
		t.Errorf("shortRev(short) = %q, want abc", got)
	}
	if got := shortRev(""); got != "" {
		t.Errorf("shortRev(empty) = %q", got)
	}
}
